# Strata Cloud Manager (SCM Pro) / PAN-OS Policy Companion Example

This PoC leaves **all security policy and NAT lifecycle management inside SCM Pro**—the controller *only* updates runtime `registered-ip` tag bindings (no PAN-OS commit required).

## 1. Least-Privilege PAN-OS Admin Role (XML API)
Create a dedicated local/SCM admin role `role-k8s-dag-sync` with **only**:
- **XML API → User-ID Agent:** `Enable` (`type=user-id` register/unregister)
- **XML API → Operational Requests:** `Enable` (`show object registered-ip all`, `show high-availability state`)
- All other permissions (`Configuration`, `Commit`, `WebUI`, `CLI`, `Import/Export`, `Log`): **Disabled**

> **Network path note:** Allow **TCP/443** *strictly* from the `pan-dag-controller` Pod/NAT IP to your VM-Series management interfaces (e.g. `10.0.255.5` / `10.0.255.6`), or expose an internal Transit **Interface Management Profile** restricted to the controller IP only.

## 2. Dynamic Address Groups (DAGs) in SCM Pro
Match strictly on the controller’s namespace-only tag format (`k8s.cl_<cluster>.ns_<namespace>`):

| DAG Object Name | Match Filter |
| :--- | :--- |
| `dag-gke-prod-billing` | `'k8s.cl_gke-prod-app-01.ns_billing'` |
| `dag-gke-prod-erp` | `'k8s.cl_gke-prod-app-01.ns_erp'` |
| `dag-gke-prod-payments` | `'k8s.cl_gke-prod-app-01.ns_payments'` |

## 3. Security Policy Order (Using Custom URL/SNI Categories — Not 32-IP FQDN Objects)
Use **Custom URL Categories** matching TLS SNI/CN so you avoid PAN-OS’s 32-IP FQDN object cap and do **not** require outbound SSL Forward Proxy decryption for hostname-only allowlists:

| Order | Rule Name | Source Zone / Address | Dest Zone | URL Category | Action |
| :--- | :--- | :--- | :--- | :--- | :--- |
| 1 | `gke-billing-egress` | `Transit` / `dag-gke-prod-billing` | `Untrust` | `cat-gke-billing-allow` (`api.stripe.com`) | Allow + Alert |
| 2 | `gke-erp-egress` | `Transit` / `dag-gke-prod-erp` | `Untrust` | `cat-gke-erp-allow` (`erp.example.com`) | Allow + Alert |
| 3 | `gke-payments-egress` | `Transit` / `dag-gke-prod-payments` | `Untrust` | `cat-gke-payments-allow` (`gateway.adyen.com`) | Allow + Alert |
| 99 | `gke-default-deny` | `Transit` / **`ag-gke-all` (STATIC Pod CIDRs)** | `Untrust` | `any` | **Deny + Log (Fail-Closed)** |

## 4. Untrust Outbound NAT Rule (Always Static!)
Anchor the outbound DIPP SNAT rule to the **static** `ag-gke-all` Pod CIDR group (`10.196.0.0/16`, etc.)—**never** to a DAG—so NAT continues working even if the controller restarts or lags.

## 5. Verifying Live Tags on PAN-OS CLI
```text
> show object registered-ip all
> show object dynamic-address-group all
> show high-availability state
```
