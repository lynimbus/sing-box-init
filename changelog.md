## sing-box 核心更新至 1.15.0-beta.5

## :memo: Release Notes

* Support connecting to multiple WireGuard peers and Tailscale exit nodes simultaneously **1**
* Add custom DERP and separate dialer options for the Tailscale endpoint **2**
* Add per-user route authorization for MASQUE server **3**
* Add F5 SAML authentication support for OpenConnect **4**
* Update MASQUE client and Tailcat options **5**
* Fixes and improvements

**1**:

Outbound and endpoint references (such as `outbound`, `final`, `detour`, `selector`, and `urltest`) now support [Tag Options](https://sing-box.sagernet.org/configuration/shared/tag-options/), allowing them to be written as objects with per-reference options.

[WireGuard](https://sing-box.sagernet.org/configuration/endpoint/wireguard/#tag-options) supports selecting a peer by [`peers.tag`](https://sing-box.sagernet.org/configuration/endpoint/wireguard/#peerstag) with `peer`, and [Tailscale](https://sing-box.sagernet.org/configuration/endpoint/tailscale/#tag-options) supports selecting an exit node per reference with `exit_node`.

`allowed_ips` in WireGuard peers is deprecated and will be removed in sing-box 1.17.0. See [Migration](https://sing-box.sagernet.org/migration/#migrate-wireguard-allowed-ips).

**2**:

The [Tailscale](https://sing-box.sagernet.org/configuration/endpoint/tailscale/) endpoint adds [`derp_region`](https://sing-box.sagernet.org/configuration/endpoint/tailscale/#derp_region), [`derp_servers`](https://sing-box.sagernet.org/configuration/endpoint/tailscale/#derp_servers), [`disable_control_derp_servers`](https://sing-box.sagernet.org/configuration/endpoint/tailscale/#disable_control_derp_servers), [`derp_dialer`](https://sing-box.sagernet.org/configuration/endpoint/tailscale/#derp_dialer), and [`wireguard_dialer`](https://sing-box.sagernet.org/configuration/endpoint/tailscale/#wireguard_dialer) to customize DERP regions or servers and configure separate dialers for DERP and direct peer connections.

**3**:

[`users.allowed_routes`](https://sing-box.sagernet.org/configuration/endpoint/masque-server/#usersallowed_routes) restricts which IP prefixes each user may advertise to a [MASQUE Server](https://sing-box.sagernet.org/configuration/endpoint/masque-server/). No client-advertised routes are accepted by default.

**4**:

The [OpenConnect Client](https://sing-box.sagernet.org/configuration/endpoint/openconnect/#external_auth_disabled) endpoint now supports SAML authentication for F5 VPN servers through the sing-box graphical clients and `sing-box api`.

**5**:

`capsule_include_context_id` in [MASQUE Client](https://sing-box.sagernet.org/configuration/endpoint/masque-client/) is replaced by [`disable_capsule_context_id`](https://sing-box.sagernet.org/configuration/endpoint/masque-client/#disable_capsule_context_id).

`derp_servers` in [Tailcat](https://sing-box.sagernet.org/configuration/inbound/tailcat/#derp_servers) now uses `server`, `server_port` and `tls` instead of `host`, `derp_port` and `cert_name`. `ipv4` and `ipv6` are removed.

> 发布页: https://github.com/SagerNet/sing-box/releases/tag/v1.15.0-beta.5
