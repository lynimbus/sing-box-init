## sing-box 核心更新至 1.15.0-beta.4

## :memo: Release Notes

* Add [connection rotation](https://sing-box.sagernet.org/configuration/shared/http-client/#connection_rotation_interval) for HTTP/2 and HTTP/3 clients **1**
* Unify HTTP/2 and QUIC receive window settings for the NaiveProxy outbound **2**
* Add WireGuard and Tailscale protocol sniffing
* Add `route_only` to the `resolve` rule action **3**
* Fixes and improvements

**1**:

For the [NaiveProxy outbound](https://sing-box.sagernet.org/configuration/outbound/naive/#connection_rotation_interval), `connection_rotation_interval` defaults to `10m` on Android and `30m` on other platforms.

**2**:

For HTTP/2, `stream_receive_window` now applies to each stream. Use `connection_receive_window` for the connection window.

`quic_session_receive_window` is deprecated and will be removed in sing-box 1.17.0. See [Migration](https://sing-box.sagernet.org/migration/#migrate-naive-receive-windows).

**3**:

[`route_only`](https://sing-box.sagernet.org/configuration/route/rule_action/#route_only) lets sing-box route by IP address while forwarding the destination domain to proxies that support it.

> 发布页: https://github.com/SagerNet/sing-box/releases/tag/v1.15.0-beta.4
