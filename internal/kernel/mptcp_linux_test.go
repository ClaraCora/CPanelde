//go:build linux

package kernel_test

import (
	"context"
	"io"
	"net"
	"os"
	"syscall"
	"testing"
	"time"

	boxlistener "github.com/sagernet/sing-box/common/listener"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/logger"
	"github.com/xtls/xray-core/transport/internet"
	"golang.org/x/sys/unix"
)

func listenerProtocol(t *testing.T, listener net.Listener) int {
	t.Helper()
	raw, err := listener.(syscall.Conn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var protocol int
	var sockErr error
	err = raw.Control(func(fd uintptr) {
		protocol, sockErr = unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_PROTOCOL)
	})
	if err != nil || sockErr != nil {
		t.Fatalf("SO_PROTOCOL: control=%v getsockopt=%v", err, sockErr)
	}
	return protocol
}

func TestKernelTCPListenerMultipathPolicy(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	// Even when the environment enables both Go TCP defaults, the kernels
	// require explicit opt-in on listeners. Probe the namespace for fallback.
	t.Setenv("GODEBUG", "multipathtcp=1")
	config := net.ListenConfig{}
	config.SetMultipathTCP(true)
	control, err := config.Listen(ctx, "tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	supportedProtocol := listenerProtocol(t, control)
	control.Close()
	switch os.Getenv("CORADE_TEST_MPTCP") {
	case "enabled":
		if supportedProtocol != unix.IPPROTO_MPTCP {
			t.Fatal("test namespace must support MPTCP")
		}
	case "disabled":
		if supportedProtocol != unix.IPPROTO_TCP {
			t.Fatal("test namespace must fall back to TCP")
		}
	}
	address := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)}
	xray := new(internet.DefaultListener)
	for _, test := range []struct {
		name     string
		explicit bool
		listen   func() (net.Listener, error)
	}{
		{"xray/default", false, func() (net.Listener, error) { return xray.Listen(ctx, address, nil) }},
		{"xray/false", false, func() (net.Listener, error) { return xray.Listen(ctx, address, &internet.SocketConfig{}) }},
		{"xray/true", true, func() (net.Listener, error) { return xray.Listen(ctx, address, &internet.SocketConfig{TcpMptcp: true}) }},
		{"sing-box/default", false, func() (net.Listener, error) {
			return boxlistener.New(boxlistener.Options{Context: ctx, Logger: logger.NOP()}).ListenTCP()
		}},
		{"sing-box/true", true, func() (net.Listener, error) {
			return boxlistener.New(boxlistener.Options{Context: ctx, Logger: logger.NOP(), Listen: option.ListenOptions{TCPMultiPath: true}}).ListenTCP()
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			listener, err := test.listen()
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			want := unix.IPPROTO_TCP
			if test.explicit {
				want = supportedProtocol
			}
			if got := listenerProtocol(t, listener); got != want {
				t.Fatalf("listen protocol=%d, want=%d", got, want)
			}
			client, err := (&net.Dialer{}).DialContext(ctx, "tcp4", listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			server, err := listener.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer server.Close()
			deadline, _ := ctx.Deadline()
			if err := server.SetReadDeadline(deadline); err != nil {
				t.Fatal(err)
			}
			if _, err := client.Write([]byte("ok")); err != nil {
				t.Fatal(err)
			}
			var sample [2]byte
			if _, err := io.ReadFull(server, sample[:]); err != nil || string(sample[:]) != "ok" {
				t.Fatalf("read=%q, err=%v", sample, err)
			}
			t.Logf("listen protocol=%d, TCP payload delivered", want)
		})
	}
}
