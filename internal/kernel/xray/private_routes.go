package xray

import (
	"fmt"
	"maps"
	"net/netip"
	"strconv"
	"strings"

	"github.com/ClaraCora/CPanelde/internal/kernel"
)

// These are the ranges already blocked by the generated routing policy. A local
// config can explicitly put a more specific destination before that policy.
var privateRouteRanges = []string{
	"10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16",
	"172.16.0.0/12", "192.0.0.0/24", "192.168.0.0/16", "198.18.0.0/15",
	"fc00::/7", "fe80::/10", "::1/128",
}

var privateRoutePrefixes = func() []netip.Prefix {
	prefixes := make([]netip.Prefix, len(privateRouteRanges))
	for i, cidr := range privateRouteRanges {
		prefixes[i] = netip.MustParsePrefix(cidr)
	}
	return prefixes
}()

func privateTarget(value string) bool {
	prefix, err := netip.ParsePrefix(value)
	if err != nil {
		addr, err := netip.ParseAddr(value)
		if err != nil {
			return false
		}
		prefix = netip.PrefixFrom(addr.Unmap(), addr.Unmap().BitLen())
	}
	for _, allowed := range privateRoutePrefixes {
		if allowed.Bits() <= prefix.Bits() && allowed.Contains(prefix.Masked().Addr()) {
			return true
		}
	}
	return false
}

type privateDestinations struct {
	outbounds []M
	tags      map[string]M
}

func hasFinalRules(settings M) bool {
	for key := range settings {
		if strings.EqualFold(key, "finalRules") {
			return true
		}
	}
	return false
}

func (d *privateDestinations) scopedFreedom(tag string, rules []M) string {
	original := d.tags[tag]
	if len(rules) == 0 || original["protocol"] != "freedom" && original["protocol"] != "direct" {
		return tag
	}
	settings, _ := original["settings"].(map[string]any)
	if hasFinalRules(settings) {
		return tag
	}
	// Preserve all match conditions on the route. Its allowance must never
	// change another route using the original outbound.
	scoped := maps.Clone(original)
	settings = maps.Clone(settings)
	if settings == nil {
		settings = M{}
	}
	settings["finalRules"] = rules
	scoped["settings"] = settings
	for i := len(d.outbounds); ; i++ {
		name := fmt.Sprintf("corade-private-%d", i)
		if d.tags[name] != nil {
			continue
		}
		scoped["tag"] = name
		d.tags[name] = scoped
		d.outbounds = append(d.outbounds, scoped)
		return name
	}
}

// A TCP/UDP hop selected by an operator can itself be an internal service. Bind
// any permission to the configured address and port on that one outbound chain.
func (d *privateDestinations) scopeChain(outer M) M {
	stream, _ := outer["streamSettings"].(M)
	socket, _ := stream["sockopt"].(M)
	legacy, _ := outer["proxySettings"].(M)
	tag, _ := socket["dialerProxy"].(string)
	if tag == "" {
		tag, _ = legacy["tag"].(string)
	}
	if tag == "" {
		return outer
	}
	settings, _ := outer["settings"].(M)
	servers := []M{settings}
	servers = kernel.MergeAppendList(servers, settings["servers"])
	servers = kernel.MergeAppendList(servers, settings["vnext"])
	var rules []M
	for _, server := range servers {
		ip, _ := server["address"].(string)
		addr, err := netip.ParseAddr(ip)
		port, portErr := strconv.ParseUint(fmt.Sprint(server["port"]), 10, 16)
		if err == nil && privateTarget(ip) && portErr == nil && port > 0 {
			rules = append(rules, M{"action": "allow", "ip": []string{addr.String()}, "port": int(port)})
		}
	}
	name := d.scopedFreedom(tag, rules)
	if name == tag {
		return outer
	}
	outer = maps.Clone(outer)
	if legacy != nil {
		legacy = maps.Clone(legacy)
		legacy["tag"] = name
		outer["proxySettings"] = legacy
	} else {
		stream = maps.Clone(stream)
		socket = maps.Clone(socket)
		socket["dialerProxy"] = name
		stream["sockopt"] = socket
		outer["streamSettings"] = stream
	}
	return outer
}

func preserveExplicitPrivateDestinations(cfg M) {
	outbounds, _ := cfg["outbounds"].([]M)
	d := privateDestinations{outbounds: outbounds, tags: make(map[string]M, len(outbounds))}
	for i, outbound := range outbounds {
		tag, _ := outbound["tag"].(string)
		settings, _ := outbound["settings"].(M)
		redirect, _ := settings["redirect"].(string)
		peer, err := netip.ParseAddrPort(redirect)
		if (outbound["protocol"] == "freedom" || outbound["protocol"] == "direct") && err == nil && peer.Port() != 0 && privateTarget(peer.Addr().String()) && !hasFinalRules(settings) {
			outbound = maps.Clone(outbound)
			settings = maps.Clone(settings)
			settings["finalRules"] = []M{{"action": "allow", "ip": []string{peer.Addr().String()}, "port": peer.Port()}}
			outbound["settings"] = settings
			outbounds[i] = outbound
		}
		d.tags[tag] = outbound
	}
	for i, outbound := range outbounds {
		d.outbounds[i] = d.scopeChain(outbound)
	}
	routing, _ := cfg["routing"].(M)
	routes, _ := routing["rules"].([]M)
	for i, route := range routes {
		tag, _ := route["outboundTag"].(string)
		var ips []string
		switch values := route["ip"].(type) {
		case []string:
			ips = values
		case []any:
			for _, value := range values {
				if ip, ok := value.(string); ok {
					ips = append(ips, ip)
				}
			}
		case string:
			ips = []string{values}
		}
		var targets []string
		for _, ip := range ips {
			if privateTarget(ip) {
				targets = append(targets, ip)
			}
		}
		if len(targets) == 0 {
			continue
		}
		allow := M{"action": "allow", "ip": targets}
		for _, key := range []string{"network", "port"} {
			if value, ok := route[key]; ok {
				allow[key] = value
			}
		}
		name := d.scopedFreedom(tag, []M{allow})
		if name != tag {
			copy := maps.Clone(route)
			copy["outboundTag"] = name
			routes[i] = copy
		}
	}
	cfg["outbounds"] = d.outbounds
}
