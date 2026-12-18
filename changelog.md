## sing-box 核心更新至 1.15.0-beta.2

## :memo: Release Notes

* Introducing our new native Windows client **1**
* Add SSTP client and server support **2**
* Add per-user address pools for VPN servers **3**
* Add `gateway_mac_address` rule item **4**
* Add `disorder` TLS fragmentation method **5**
* Support CIDR prefixes in bind addresses **6**
* Fixes and improvements

**1**:

Our new native [Windows client](https://sing-box.sagernet.org/clients/desktop/) is developed in its own [repository](https://github.com/SagerNet/sing-box-for-windows) and distributed alongside sing-box on [GitHub Releases](https://github.com/SagerNet/sing-box/releases).

**2**:

See [SSTP Client](https://sing-box.sagernet.org/configuration/endpoint/sstp-client/), [SSTP Server](https://sing-box.sagernet.org/configuration/endpoint/sstp-server/) and [SSTP DNS Server](https://sing-box.sagernet.org/configuration/dns/server/sstp/).

**3**:

`users.address` reserves IP prefixes within the server's address pool for individual users.

See [OpenVPN Server](https://sing-box.sagernet.org/configuration/endpoint/openvpn-server/#usersaddress), [IKEv2 Server](https://sing-box.sagernet.org/configuration/endpoint/ikev2-server/#usersaddress), [MASQUE Server](https://sing-box.sagernet.org/configuration/endpoint/masque-server/#usersaddress) and [SSTP Server](https://sing-box.sagernet.org/configuration/endpoint/sstp-server/#usersaddress).

**4**:

See [Route Rule](https://sing-box.sagernet.org/configuration/route/rule/#gateway_mac_address) and [DNS Rule](https://sing-box.sagernet.org/configuration/dns/rule/#gateway_mac_address).

**5**:

`disorder` fragments the TLS handshake into multiple TCP segments with out-of-order delivery.

[`fragment`](https://sing-box.sagernet.org/configuration/shared/tls/#fragment) and [`tls_fragment`](https://sing-box.sagernet.org/configuration/route/rule_action/#tls_fragment) now accept `segment`, `disorder` or `record`.

Boolean values for `fragment` and `tls_fragment`, as well as `record_fragment` and `tls_record_fragment`, are deprecated and will be removed in sing-box 1.17.0. See [Migration](https://sing-box.sagernet.org/migration/#migrate-tls-fragmentation-options).

**6**:

[`inet4_bind_address`](https://sing-box.sagernet.org/configuration/shared/dial/#inet4_bind_address) and [`inet6_bind_address`](https://sing-box.sagernet.org/configuration/shared/dial/#inet6_bind_address) now accept CIDR prefixes to select a matching local address.

> 发布页: https://github.com/SagerNet/sing-box/releases/tag/v1.15.0-beta.2

## 模块变更

- AGENTS.md
- src/vowifi.go
- src/vowifi_reply.go
- src/vowifi_rmnet.go
- src/watchdog.go
