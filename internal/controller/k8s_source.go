// Copyright 2026 Michal Ajduk
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package controller

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	authv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/example/pan-k8s-dag-poc/internal/tagger"
)

// BuildK8sClientset creates a Kubernetes clientset from kubeconfig or in-cluster ServiceAccount config.
func BuildK8sClientset(kubeconfig string) (*kubernetes.Clientset, error) {
	var (
		restCfg *rest.Config
		err     error
	)
	if kubeconfig != "" {
		restCfg, err = clientcmd.BuildConfigFromFlags("", kubeconfig)
	} else {
		restCfg, err = rest.InClusterConfig()
	}
	if err != nil {
		return nil, fmt.Errorf("build kubernetes rest config: %w", err)
	}
	clientset, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		return nil, fmt.Errorf("create kubernetes clientset: %w", err)
	}
	return clientset, nil
}

// NewK8sTokenReviewer returns a TokenReviewFunc backed by Kubernetes authentication.k8s.io/v1 TokenReview.
// Only ServiceAccount identities (system:serviceaccount:<ns>:<name>) are accepted.
func NewK8sTokenReviewer(clientset kubernetes.Interface, audience string) TokenReviewFunc {
	return func(ctx context.Context, token string) (string, bool, error) {
		spec := authv1.TokenReviewSpec{Token: token}
		if audience != "" {
			spec.Audiences = []string{audience}
		}
		res, err := clientset.AuthenticationV1().TokenReviews().Create(ctx, &authv1.TokenReview{
			Spec: spec,
		}, metav1.CreateOptions{})
		if err != nil {
			return "", false, err
		}
		if !res.Status.Authenticated {
			return "", false, nil
		}
		// Standard Kubernetes ServiceAccount username format: system:serviceaccount:<namespace>:<name>
		parts := strings.Split(res.Status.User.Username, ":")
		if len(parts) != 4 || parts[0] != "system" || parts[1] != "serviceaccount" || parts[2] == "" {
			return "", false, nil
		}
		return parts[2], true, nil
	}
}

// StartK8sInformers starts the read-only Pod SharedIndexInformer and (when namespaceLabelSelector
// is non-empty) a Namespace SharedIndexInformer that dynamically filters opted-in namespaces.
// It waits for all informer caches to sync and calls ctrl.MarkInformerSynced() before returning.
func StartK8sInformers(
	ctx context.Context,
	clientset kubernetes.Interface,
	resync time.Duration,
	namespaceLabelSelector string,
	ctrl *Controller,
	log *slog.Logger,
) error {
	factory := informers.NewSharedInformerFactory(clientset, resync)
	var (
		synced     []cache.InformerSynced
		nsInformer cache.SharedIndexInformer
		nsSelector labels.Selector
	)

	if selStr := strings.TrimSpace(namespaceLabelSelector); selStr != "" {
		selector, err := labels.Parse(selStr)
		if err != nil {
			return fmt.Errorf("parse namespace label selector %q: %w", selStr, err)
		}
		nsSelector = selector
		nsInformer = factory.Core().V1().Namespaces().Informer()
		_, err = nsInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
			AddFunc: func(obj any) {
				if ns, ok := obj.(*corev1.Namespace); ok {
					ctrl.OnNamespaceUpsert(ns.Name, selector.Matches(labels.Set(ns.Labels)))
				}
			},
			UpdateFunc: func(oldObj, newObj any) {
				oldNS, ok1 := oldObj.(*corev1.Namespace)
				newNS, ok2 := newObj.(*corev1.Namespace)
				if !ok1 || !ok2 {
					return
				}
				oldMatch := selector.Matches(labels.Set(oldNS.Labels))
				newMatch := selector.Matches(labels.Set(newNS.Labels))
				if oldMatch != newMatch {
					log.Info("namespace label match changed", "namespace", newNS.Name, "matched", newMatch, "selector", selStr)
				}
				ctrl.OnNamespaceUpsert(newNS.Name, newMatch)
			},
			DeleteFunc: func(obj any) {
				ns, ok := obj.(*corev1.Namespace)
				if !ok {
					tombstone, ok := obj.(cache.DeletedFinalStateUnknown)
					if !ok {
						return
					}
					ns, ok = tombstone.Obj.(*corev1.Namespace)
					if !ok {
						return
					}
				}
				ctrl.OnNamespaceDelete(ns.Name)
			},
		})
		if err != nil {
			return fmt.Errorf("register namespace event handler: %w", err)
		}
		synced = append(synced, nsInformer.HasSynced)
		log.Info("enabled dynamic namespace label watch", "selector", selStr)
	}

	podInformer := factory.Core().V1().Pods().Informer()
	_, err := podInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) {
			if pod, ok := obj.(*corev1.Pod); ok {
				ctrl.OnPodUpsert(toSnapshot(pod))
			}
		},
		UpdateFunc: func(oldObj, newObj any) {
			oldPod, ok1 := oldObj.(*corev1.Pod)
			newPod, ok2 := newObj.(*corev1.Pod)
			if !ok1 || !ok2 {
				return
			}
			oldSnap, newSnap := toSnapshot(oldPod), toSnapshot(newPod)
			// Ignore noisy probe/condition updates that cannot affect IP-to-tag membership.
			if oldSnap.Equal(newSnap) {
				return
			}
			ctrl.OnPodUpsert(newSnap)
		},
		DeleteFunc: func(obj any) {
			pod, ok := obj.(*corev1.Pod)
			if !ok {
				tombstone, ok := obj.(cache.DeletedFinalStateUnknown)
				if !ok {
					return
				}
				pod, ok = tombstone.Obj.(*corev1.Pod)
				if !ok {
					return
				}
			}
			ctrl.OnPodDelete(toSnapshot(pod))
		},
	})
	if err != nil {
		return fmt.Errorf("register pod event handler: %w", err)
	}
	synced = append(synced, podInformer.HasSynced)

	factory.Start(ctx.Done())
	log.Info("waiting for kubernetes informer caches to sync")
	if !cache.WaitForCacheSync(ctx.Done(), synced...) {
		return fmt.Errorf("timed out waiting for kubernetes informer caches to sync")
	}
	// Seed directly from informer stores before returning so initial ReconcileFull never races
	// against asynchronous AddFunc delivery and prematurely unregisters running pods.
	if nsInformer != nil {
		for _, obj := range nsInformer.GetStore().List() {
			if ns, ok := obj.(*corev1.Namespace); ok {
				ctrl.OnNamespaceUpsert(ns.Name, nsSelector.Matches(labels.Set(ns.Labels)))
			}
		}
	}
	for _, obj := range podInformer.GetStore().List() {
		if pod, ok := obj.(*corev1.Pod); ok {
			ctrl.OnPodUpsert(toSnapshot(pod))
		}
	}
	ctrl.MarkInformerSynced()
	log.Info("kubernetes informer caches synced")
	return nil
}

func toSnapshot(p *corev1.Pod) tagger.PodSnapshot {
	var ips []string
	if len(p.Status.PodIPs) > 0 {
		ips = make([]string, 0, len(p.Status.PodIPs))
		for _, entry := range p.Status.PodIPs {
			if entry.IP != "" {
				ips = append(ips, entry.IP)
			}
		}
	}
	return tagger.PodSnapshot{
		UID:         string(p.UID),
		Name:        p.Name,
		Namespace:   p.Namespace,
		PodIP:       p.Status.PodIP,
		PodIPs:      ips,
		HostNetwork: p.Spec.HostNetwork,
		Phase:       string(p.Status.Phase),
		Deleting:    p.DeletionTimestamp != nil,
	}
}
