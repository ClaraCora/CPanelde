package xray

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"testing"
	"time"

	xnet "github.com/xtls/xray-core/common/net"
	core "github.com/xtls/xray-core/core"
)

func TestPrivateFinalRulesAreScopedToExplicitRoutesAndChainTargets(t *testing.T) {
	direct := M{"tag": "direct", "protocol": "freedom"}
	strict := M{"tag": "strict", "protocol": "freedom", "settings": M{"finalRules": []M{{"action": "block"}}}}
	chain := M{"tag": "office", "protocol": "http", "settings": M{"servers": []M{{"address": "10.0.1.8", "port": 8080}}}, "streamSettings": M{"sockopt": M{"dialerProxy": "direct"}}}
	routes := []M{
		{"ip": []string{"10.0.0.0/24"}, "port": "443", "source": []string{"192.168.0.1"}, "outboundTag": "direct"},
		{"ip": []string{"0.0.0.0/0"}, "outboundTag": "direct"},
		{"ip": []string{"10.0.0.0/24"}, "outboundTag": "strict"},
	}
	cfg := M{"outbounds": []M{direct, strict, chain}, "routing": M{"rules": routes}}
	preserveExplicitPrivateDestinations(cfg)
	out := cfg["outbounds"].([]M)
	if len(out) != 5 || direct["settings"] != nil || routes[1]["outboundTag"] != "direct" || routes[2]["outboundTag"] != "strict" {
		t.Fatalf("default or explicit operator policy changed: %+v", cfg)
	}
	tag := out[2]["streamSettings"].(M)["sockopt"].(M)["dialerProxy"]
	if tag == "direct" || routes[0]["outboundTag"] == tag || routes[0]["outboundTag"] == "direct" {
		t.Fatal("private chain and explicit route must have separate outbounds")
	}
	if got := routes[0]["source"].([]string); len(got) != 1 || got[0] != "192.168.0.1" {
		t.Fatal("source restriction lost")
	}
	for _, o := range out[3:] {
		r := o["settings"].(M)["finalRules"].([]M)[0]
		if o["tag"] == tag {
			if r["port"] != 8080 || r["ip"].([]string)[0] != "10.0.1.8" {
				t.Fatal("private hop allowance changed")
			}
		} else if r["port"] != "443" || r["ip"].([]string)[0] != "10.0.0.0/24" {
			t.Fatal("route allowance changed")
		}
	}
}

func TestPrivateChainRequiresFixedPort(t *testing.T) {
	for _, port := range []any{nil, 0, -1, 65536, 1.5, "1-65535", "80,443"} {
		chain := M{
			"settings":       M{"address": "10.0.0.2", "port": port},
			"streamSettings": M{"sockopt": M{"dialerProxy": "direct"}},
		}
		cfg := M{"outbounds": []M{{"protocol": "freedom", "tag": "direct"}, chain}}
		preserveExplicitPrivateDestinations(cfg)
		if len(cfg["outbounds"].([]M)) != 2 {
			t.Errorf("unexpected private allowance for port %v", port)
		}
	}
}

func TestChainedDialUsesOwningEmbeddedInstance(t *testing.T) {
	clients := make([]*core.Instance, 0, 2)
	for i, legacy := range []bool{true, false} {
		echo, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { echo.Close() })
		go func() {
			c, err := echo.Accept()
			if err == nil {
				defer c.Close()
				var request [1]byte
				if _, err = io.ReadFull(c, request[:]); err == nil {
					c.Write([]byte{byte(i)})
				}
			}
		}()
		via := M{"protocol": "freedom", "tag": "first"}
		if legacy {
			via["proxySettings"] = M{"tag": "next"}
		} else {
			via["streamSettings"] = M{"sockopt": M{"dialerProxy": "next"}}
		}
		data, err := json.Marshal(M{"outbounds": []M{via, {"protocol": "freedom", "tag": "next", "settings": M{"redirect": echo.Addr().String()}}}})
		if err != nil {
			t.Fatal(err)
		}
		inst, err := core.StartInstance("json", data)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { inst.Close() })
		clients = append(clients, inst)
	}
	for i, inst := range clients {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		t.Cleanup(cancel)
		c, err := core.Dial(ctx, inst, xnet.TCPDestination(xnet.LocalHostIP, 1))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		done := make(chan error, 1)
		var reply [1]byte
		go func() {
			if _, err := c.Write([]byte{'x'}); err != nil {
				done <- err
				return
			}
			_, err := io.ReadFull(c, reply[:])
			done <- err
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			if reply[0] != byte(i) {
				t.Fatalf("instance %d used remote instance %d", i, reply[0])
			}
		case <-ctx.Done():
			c.Close()
			t.Fatal("local chain timed out")
		}
	}
}
