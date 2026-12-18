## sing-box 核心更新至 1.15.0-beta.1

## :memo: Release Notes

* Add IKEv2 client and server support **1**
* Improve MASQUE client interoperability **2**
* Fixes and improvements

**1**:

The new [IKEv2 Client](https://sing-box.sagernet.org/configuration/endpoint/ikev2-client/) and [IKEv2 Server](https://sing-box.sagernet.org/configuration/endpoint/ikev2-server/) endpoints provide IKEv2/IPsec VPN support. The new [IKEv2 DNS server](https://sing-box.sagernet.org/configuration/dns/server/ikev2/) uses DNS settings provided by the VPN server.

**2**:

The [MASQUE Client](https://sing-box.sagernet.org/configuration/endpoint/masque-client/) now supports static tunnel addresses and new protocol options for compatibility with more servers.

> 发布页: https://github.com/SagerNet/sing-box/releases/tag/v1.15.0-beta.1

## 模块变更

- AGENTS.md
- src/vowifi.go
- src/watchdog.go
