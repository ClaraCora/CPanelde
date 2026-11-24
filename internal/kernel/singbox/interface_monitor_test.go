//go:build linux || windows || darwin

package singbox

import (
	"errors"
	"sync/atomic"
	"testing"

	"time"

	tun "github.com/sagernet/sing-tun"
	"github.com/sagernet/sing/common/control"
	"github.com/sagernet/sing/common/logger"
	"github.com/sagernet/sing/common/x/list"
)

type monitorEvents struct {
	tun.NetworkUpdateMonitor
	callbacks list.List[tun.NetworkUpdateCallback]
}

func (e *monitorEvents) RegisterCallback(callback tun.NetworkUpdateCallback) *list.Element[tun.NetworkUpdateCallback] {
	return e.callbacks.PushBack(callback)
}

func (e *monitorEvents) UnregisterCallback(element *list.Element[tun.NetworkUpdateCallback]) {
	e.callbacks.Remove(element)
}

type slowInterfaceFinder struct {
	control.InterfaceFinder
	calls   atomic.Int32
	entered chan struct{}
	resume  chan struct{}
}

func (f *slowInterfaceFinder) Update() error {
	if f.calls.Add(1) > 1 {
		f.entered <- struct{}{}
		<-f.resume
	}
	// Keep this scheduling test independent of the host routing table.
	return errors.New("test interface unavailable")
}

func TestDefaultInterfaceMonitorDebounce(t *testing.T) {
	events := new(monitorEvents)
	finder := &slowInterfaceFinder{resume: make(chan struct{}), entered: make(chan struct{}, 4)}
	monitor, err := tun.NewDefaultInterfaceMonitor(events, logger.NOP(), tun.DefaultInterfaceMonitorOptions{InterfaceFinder: finder})
	if err != nil {
		t.Fatal(err)
	}
	if err := monitor.Start(); err != nil {
		t.Fatal(err)
	}
	defer monitor.Close()
	notify := events.callbacks.Front().Value
	notify()
	select {
	case <-finder.entered:
	case <-time.After(5 * time.Second):
		close(finder.resume)
		t.Fatal("first timer never started its check")
	}

	// Hold the first check beyond the one-second debounce. A second check
	// must be delivered, but only after the first one returns.
	notify()
	select {
	case <-finder.entered:
		t.Error("second timer ran concurrently with the first check")
	case <-time.After(1500 * time.Millisecond):
	}
	close(finder.resume)
	if !t.Failed() {
		select {
		case <-finder.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("second notification was lost")
		}
	}

	notify()
	if err := monitor.Close(); err != nil {
		t.Fatal(err)
	}
	// A network monitor may have copied the callback before unregistering.
	notify()
	select {
	case <-finder.entered:
		t.Error("closed monitor started another check")
	case <-time.After(1500 * time.Millisecond):
	}
	if events.callbacks.Front() != nil {
		t.Fatal("closed monitor kept its network callback registered")
	}
}
