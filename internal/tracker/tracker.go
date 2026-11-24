package tracker

import (
	"maps"
	"sync"
	"sync/atomic"

	"github.com/ClaraCora/CPanelde/internal/nlog"
)

// snapshot is an immutable point-in-time view of tracker state.
// It is swapped atomically so readers never block writers.
type snapshot struct {
	aliveIPs  map[int]map[string]bool // userID → set of source IPs
	connCount int
	inSpeed   int64
	outSpeed  int64
}

// Tracker computes per-user traffic deltas from cumulative counters
// provided by the kernel, and accumulates totals for panel reporting.
//
// Architecture: the kernel maintains per-user atomic counters and IP sets.
// Each tick, the service calls Process() with cumulative per-user traffic.
// Tracker computes deltas against the previous cycle's values — O(users),
// not O(connections).
//
// Process and report drains serialize accounting with mu. Current-state
// readers use the immutable kernel snapshot published by Process.
type Tracker struct {
	mu sync.Mutex

	// lastSeen stores the cumulative traffic from the previous Process() call.
	// Protected by mu — only written by Process.
	lastSeen map[int][2]int64 // userID → [upload, download] cumulative

	// pending accumulates deltas between flushes.
	// Protected by mu — written by Process, drained by FlushTraffic.
	pendingTraffic map[int][2]int64

	// live holds the current snapshot, swapped atomically.
	// Readers load this pointer without any lock.
	live atomic.Pointer[snapshot]

	// lastReportedIPs is the immutable kernel snapshot used by the last
	// change-only telemetry report. Device presence has its own cadence.
	lastReportedIPs map[int]map[string]bool
	hadDevices      bool
}

func New() *Tracker {
	t := &Tracker{
		lastSeen:       make(map[int][2]int64),
		pendingTraffic: make(map[int][2]int64),
	}
	// Publish initial empty snapshot.
	t.live.Store(&snapshot{})
	return t
}

// Process computes per-user traffic deltas from cumulative kernel counters.
// Also stores alive IPs and connection count. O(users).
//
// This is the only writer to lastSeen and pendingTraffic.
// After computing deltas, it publishes a new snapshot for lock-free reads.
func (t *Tracker) Process(
	cumTraffic map[int][2]int64,
	kernelAliveIPs map[int]map[string]bool,
	connCount int,
) {
	t.mu.Lock()
	defer t.mu.Unlock()

	var cycleIn, cycleOut int64

	for uid, cum := range cumTraffic {
		prev := t.lastSeen[uid]
		deltaUp := cum[0] - prev[0]
		deltaDown := cum[1] - prev[1]

		// Guard against counter reset (kernel restart).
		if deltaUp < 0 {
			deltaUp = cum[0]
		}
		if deltaDown < 0 {
			deltaDown = cum[1]
		}

		t.lastSeen[uid] = cum

		if deltaUp > 0 || deltaDown > 0 {
			cur := t.pendingTraffic[uid]
			cur[0] += deltaUp
			cur[1] += deltaDown
			t.pendingTraffic[uid] = cur

			cycleOut += deltaUp
			cycleIn += deltaDown
		}
	}

	t.live.Store(&snapshot{
		aliveIPs:  kernelAliveIPs, // kernel provides a fresh snapshot each tick
		connCount: connCount,
		inSpeed:   cycleIn,
		outSpeed:  cycleOut,
	})
}

// FlushTraffic returns accumulated per-user traffic and resets the pending buffer.
func (t *Tracker) FlushTraffic() map[int][2]int64 {
	t.mu.Lock()
	data := t.pendingTraffic
	t.pendingTraffic = make(map[int][2]int64, len(data))
	t.mu.Unlock()
	return data
}

// RestoreTraffic adds traffic back (used when push to panel fails).
func (t *Tracker) RestoreTraffic(data map[int][2]int64) {
	t.mu.Lock()
	for uid, d := range data {
		cur := t.pendingTraffic[uid]
		cur[0] += d[0]
		cur[1] += d[1]
		t.pendingTraffic[uid] = cur
	}
	t.mu.Unlock()
}

// HasTraffic returns true if there is accumulated traffic to report.
func (t *Tracker) HasTraffic() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.pendingTraffic) > 0
}

// FlushAliveIPs returns a change-only snapshot for normal telemetry.
func (t *Tracker) FlushAliveIPs() map[int][]string {
	t.mu.Lock()
	defer t.mu.Unlock()
	ips := t.live.Load().aliveIPs
	if maps.EqualFunc(ips, t.lastReportedIPs, maps.Equal[map[string]bool, map[string]bool]) {
		return nil
	}
	t.lastReportedIPs = ips
	return listAliveIPs(ips)
}

// DevicePresence refreshes last-seen times even when connections stay open.
// Return one empty snapshot on disconnect, then nil for idle retry ticks.
func (t *Tracker) DevicePresence() map[int][]string {
	t.mu.Lock()
	defer t.mu.Unlock()
	ips := t.live.Load().aliveIPs
	if len(ips) == 0 && !t.hadDevices {
		return nil
	}
	t.hadDevices = len(ips) > 0
	return listAliveIPs(ips)
}

func listAliveIPs(sets map[int]map[string]bool) map[int][]string {
	result := make(map[int][]string, len(sets))
	for uid, ips := range sets {
		list := make([]string, 0, len(ips))
		for ip := range ips {
			list = append(list, ip)
		}
		result[uid] = list
	}
	return result
}

// CurrentOnline returns per-user device counts from the latest kernel sample.
func (t *Tracker) CurrentOnline() map[int]int {
	ips := t.live.Load().aliveIPs
	online := make(map[int]int, len(ips))
	for uid, addresses := range ips {
		online[uid] = len(addresses)
	}
	return online
}

// LogStats logs current tracking statistics.
// Lock-free: reads from live snapshot.
func (t *Tracker) LogStats() {
	s := t.live.Load()
	nlog.TrackerStats(s.connCount, len(s.aliveIPs))
}

// ActiveConnections returns the last observed active connection count.
// Lock-free: reads from live snapshot.
func (t *Tracker) ActiveConnections() int {
	return t.live.Load().connCount
}

// TotalConnections is deprecated — no longer tracked per-connection.
// Returns 0 for backward compatibility.
func (t *Tracker) TotalConnections() int64 {
	return 0
}

// InboundSpeed returns the last observed inbound (download) speed in bytes/second.
// Lock-free: reads from live snapshot.
func (t *Tracker) InboundSpeed() int64 {
	return t.live.Load().inSpeed / 10
}

// OutboundSpeed returns the last observed outbound (upload) speed in bytes/second.
// Lock-free: reads from live snapshot.
func (t *Tracker) OutboundSpeed() int64 {
	return t.live.Load().outSpeed / 10
}
