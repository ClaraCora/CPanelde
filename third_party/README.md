# Audited Xray fork

`xray-core/` is the complete Go module from
`github.com/cedar2025/Xray-core@v0.0.0-20260409213332-f47935539965`.
Its LICENSE and original source files are retained. A local module replacement
preserves the custom bandwidth manager used by this Agent and makes the security
backport reproducible without modifying a global module cache at build time.

The TLS security backport uses the three files in upstream XTLS
commit `64fada32b5b9e6ae064a038fa0e4e2b766499bd5` (GHSA-5wf9-h793-w73c):

- TLS CA pinning rejects an empty verification name.
- gRPC and Hysteria pass their destination to TLS configuration.

The local Hysteria inbound also reads the authenticated identity behind the
stats wrapper so per-user traffic is counted.

The top-level module selects patched shared dependencies through Go MVS.
`go test ./internal/kernel/xray` must continue to verify both certificate-name
checks and the custom bandwidth manager whenever this fork is refreshed.

## Audited sing-box fork

`sing-box/` retains `github.com/cedar2025/sing-box@v1.14.0-alpha.2.0.20260316103356-2e665cb7e295`, including its LICENSE and custom features.
The v2rayhttp and v2raygrpclite clients now own their HTTP/2 connections and close
those connections through public APIs. This replaces the old unsafe pointer and
`go:linkname` access to a private x/net pool, removed by Go 1.27, and allows the
patched x/net dependency to be used without losing force-close behavior.

Route rules also support an `auth_user_scope` condition. The embedding Agent supplies
a per-instance lookup of the authenticated user’s current routing role for hot updates.

## VMess and VLESS authentication

`sing-vmess/` retains `github.com/sagernet/sing-vmess@v0.2.8-0.20250909125414-3aed155119a1` and its LICENSE. VMess and VLESS publish credential maps as a single revision. VMess keeps its replay filter and updates legacy alter-ID keys while the listener runs. Their sing-box inbounds and the local Trojan transport carry the authenticated user name into TCP and UDP routing.

The root CI runs `go test -race github.com/sagernet/sing-vmess/...` to include the nested module’s legacy-key timer and replay-filter regression. The Agent integration test `TestProxyAuthenticationDuringUserHotSwap` exercises real VMess, VLESS and Trojan handshakes and verifies user traffic attribution while accounts change.

## QUIC and Shadowsocks authentication

`sing-quic/` retains the Go sources and license from `github.com/sagernet/sing-quic@v0.6.0`
(`h1:dhrFnP45wgVKEOT1EvtsToxdzRnHIDIAgj6WHV9pLyM=`).
`sing-shadowsocks/` retains those from `github.com/sagernet/sing-shadowsocks@v0.2.8`
(`h1:PURj5PRoAkqeHh2ZW205RWzN9E9RtKCVCzByXruQWfE=`).
TUIC, Hysteria2 and multi-user Shadowsocks publish complete credential tables after validation.
Their sing-box inbounds pass the authenticated name into TCP and UDP routing. QUIC connections
retain their identity when later streams open after an account update. The root module pins
`github.com/sagernet/sing@v0.8.12` for its synchronized `TimeoutPacketConn`
in concurrent UDP reads and writes. The Shadowsocks services keep their replay and NAT state across updates. AEAD NAT entries include the credential fingerprint
so user-list reordering preserves UDP sessions and distinct credentials on one endpoint remain separate.

## Source archives and licenses

The local `sing-tun/` source uses `github.com/sagernet/sing-tun@v0.8.3-0.20260311132553-5485872f601f`.

The Xray source carries MPL-2.0. The SagerNet module trees carry GPL-3.0-or-later. Each tree includes the original upstream LICENSE. The root `go.mod` resolves each module to its directory here, including transitive imports from both kernels. The source archive checksums below identify the baseline for reviewing local changes.

| Directory | Go module archive checksum |
| --- | --- |
| xray-core | `h1:fuJYmFZ1N58sIA9LqzOcEhJrxeWsvBKPOR4mvZLtWig=` |
| sing-box | `h1:bmtrfItcjIJ/jGfz17Ic1WBzjPP3aBdAGgagL8X5IPQ=` |
| sing-vmess | `h1:aSwUNYUkVyVvdmBSufR8/nRFonwJeKSIROxHcm5br9o=` |
| sing-quic | `h1:dhrFnP45wgVKEOT1EvtsToxdzRnHIDIAgj6WHV9pLyM=` |
| sing-shadowsocks | `h1:PURj5PRoAkqeHh2ZW205RWzN9E9RtKCVCzByXruQWfE=` |
| sing-tun | `h1:uj3rzedphq1AiL0PpuVoob5RtKsPBcMRd8aqo+q0rqA=` |

Use `go mod download -json MODULE@VERSION` with the source coordinates above to obtain the archive checksum in `Sum` and the extracted directory in `Dir`. Compare that directory with the local tree when refreshing patches. Run nested-module tests from the Agent root by import path so they use the release dependency graph.

## Default interface monitoring

`sing-tun/` retains the build sources, embedded drivers, README files and license
from `github.com/sagernet/sing-tun@v0.8.3-0.20260311132553-5485872f601f`.
The shared monitor backports timer and interface-check serialization from upstream
commit `7c73233bd0fb0dae02e76505af888ef729319be9`. Closing the monitor also
cancels its timer and ignores notifications already copied by the network monitor.
The pinned sing-box fork continues using the original single-interface API.
`TestDefaultInterfaceMonitorDebounce` exercises overlapping timers and shutdown.

## Review and secret-scan policy

The patched module trees are release inputs and must be committed with the Agent.
The Xray ignore file has two narrow exceptions to retain an upstream debug
source file and a buffer-test fixture, which its original patterns excluded.
Do not remove LICENSE files or replace these trees with build-time cache edits.

The root `.gitleaks.toml` permits only exact reviewed lines in exact paths:
upstream documentation/example passwords and WireGuard test vectors, the public
OAuth client ID in `service/ccm/credential.go`, and Go symbol references such as
`qtls.HKDFLabelKeyV2` and `blake2b.Size256` mistakenly classified as secrets.
The rest of the production vendor source remains scanned. Refreshing a
module requires reviewing changed exceptions, the Xray TLS regression and the
HTTP/2 reset/reconnect tests, as well as both Linux architecture builds.
