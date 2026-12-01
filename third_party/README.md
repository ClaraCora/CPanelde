# Audited Xray fork

`xray-core/` is the Go module archive for official XTLS/Xray-core v26.11.9,
commit `676eaf66f8f05d4d558ee7a74b4736623d3feeb9`, published to Go as
`v1.260327.1-0.20261109052709-676eaf66f8f0`. Its original MPL-2.0 license is retained.
The per-user bandwidth manager and mux handling from cedar2025/Xray-core
`f47935539965` are ported to the new dispatcher. The official base includes
certificate-name verification, authenticated Hysteria accounting, and the opt-in
MPTCP listener default. The embedded copy additionally synchronizes Hysteria UDP
session cleanup and stream authentication and binds chained dials to their owning instance.

Panel-defined outbound chains use `streamSettings.sockopt.dialerProxy`. The native
configuration parser also accepts older `proxySettings.tag` and preserves its
transport-layer choice. An explicit private IP route or fixed private hop receives
a route- or chain-specific allowance. Explicit operator `freedom.settings.finalRules`
take precedence. When a hostname resolves to a private IP, use a dedicated native
freedom outbound with an explicit final rule for the intended destination range.

Use `go test -race ./internal/kernel/xray github.com/xtls/xray-core/features/bandwidth github.com/xtls/xray-core/app/dispatcher github.com/xtls/xray-core/common/mux`
to check transport accounting, TLS, rate limits and instance-isolated chaining.

## Audited sing-box fork

The local copy is based on SagerNet/sing-box v1.14.6 at
`a713aee3058f97f3facc98e85244a3e73c82dca1`. The HTTP and mixed inbounds
use the bounded HTTP request reader from the selected sing module. The embedded
TCP listener explicitly applies the node's MPTCP setting.

The Agent retains per-instance role-based routing, hot updates of credentials
and route configuration, and HTTP/2 transport reset and reconnect. VMess and
VLESS publish complete credential tables atomically. The QUIC and Shadowsocks
adapters carry the authenticated identity into packet routing and traffic counters.
Regression tests cover existing QUIC streams, UDP sessions, replay state, directional
accounting on the packet fast path and recovery after a failed reconfiguration.
The interface monitor serializes interface checks and ignores pending callbacks after close.

## Module baselines

The root `go.mod` replaces the six modules below with local trees. Each tree
includes its upstream license. The Go archive checksums identify the unmodified
baselines for reviewing the Agent patches.

| Directory | Official Go module version | Archive checksum |
| --- | --- | --- |
| xray-core | `v1.260327.1-0.20261109052709-676eaf66f8f0` | `h1:p2uoadP+ulClbJ9dn+QioF2SfBqRly6VoKJosHqwcRo=` |
| sing-box | `v1.14.6` | `h1:pujdpYpJ3rT7zmmJBApg0AxLQVibsL3SmeaCUAvp9MM=` |
| sing-vmess | `v0.2.9-0.20261124075649-4acc92a6f6c6` | `h1:vyyQcx1p4dVam3oHPbxIUp/bzP1vKmHaidQ42iuRMa4=` |
| sing-quic | `v0.7.2-0.20261126024618-6fa4bb84d0bd` | `h1:jIAfNxfT9t/+SAyPRfE6etO88W7Usjx5wRHtTw/AXaI=` |
| sing-shadowsocks | `v0.2.9-0.20260929204512-65740e0f0e3e` | `h1:LKgE/uuqp/D2kgxYViOz8vf4slaCUfpFywXjtuwD5gU=` |
| sing-tun | `v0.9.7-0.20261126024553-adc31e26d330` | `h1:ZyIZMMum+/QYiN7BS7+Gdq6FbLYAsdGzdcq7/I9TLXg=` |

The signed release metadata records both official kernel versions, upstream commits
and Git tree IDs of the actual embedded copies. The Agent source commit in the
same manifest identifies the adapter and support-module patches as well.
To reproduce the compatibility checks, use the root security workflow's build
tags and nested-package test commands for both Linux release architectures.

## Review and secret scanning

Keep the vendored build inputs and their original licenses under version control.
The root `.gitleaks.toml` limits reviewed fixture exceptions to explicit paths
and lines, including the public.example ECH test fixture in Xray's xdrive tests.
