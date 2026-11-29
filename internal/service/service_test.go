package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/ClaraCora/CPanelde/internal/cert"
	"github.com/ClaraCora/CPanelde/internal/config"
	"github.com/ClaraCora/CPanelde/internal/controlplane"
	"github.com/ClaraCora/CPanelde/internal/kernel"
	"github.com/ClaraCora/CPanelde/internal/limiter"
	"github.com/ClaraCora/CPanelde/internal/model"
	"golang.org/x/time/rate"
)

type reportTestControlPlane struct {
	mu       sync.Mutex
	failNext bool
	reports  []controlplane.ReportPayload
}

func (p *reportTestControlPlane) Initial(context.Context, func() map[string]interface{}, chan<- controlplane.Event, chan<- controlplane.StatusChange) (controlplane.Bootstrap, error) {
	return controlplane.Bootstrap{}, nil
}
func (p *reportTestControlPlane) Poll(context.Context) (controlplane.Snapshot, error) {
	return controlplane.Snapshot{}, nil
}
func (p *reportTestControlPlane) Discover(context.Context, func() map[string]interface{}, chan<- controlplane.Event, chan<- controlplane.StatusChange) (controlplane.PushClient, error) {
	return nil, nil
}
func (p *reportTestControlPlane) Metrics() controlplane.APIMetrics { return controlplane.APIMetrics{} }
func (p *reportTestControlPlane) SupportsPolling() bool            { return true }
func (p *reportTestControlPlane) SupportsDiscovery() bool          { return false }
func (p *reportTestControlPlane) SupportsReporting() bool          { return true }
func (p *reportTestControlPlane) SupportsDeviceReports() bool      { return false }
func (p *reportTestControlPlane) Report(payload controlplane.ReportPayload) error {
	p.mu.Lock()
	p.reports = append(p.reports, cloneReportPayload(payload))
	fail := p.failNext
	p.failNext = false
	p.mu.Unlock()
	if fail {
		return errors.New("response lost")
	}
	return nil
}
func (p *reportTestControlPlane) ReportDevices(controlplane.PushClient, map[int][]string) {}

func (p *reportTestControlPlane) snapshotReports() []controlplane.ReportPayload {
	p.mu.Lock()
	defer p.mu.Unlock()
	result := make([]controlplane.ReportPayload, len(p.reports))
	for i, report := range p.reports {
		result[i] = cloneReportPayload(report)
	}
	return result
}

func TestReportBatchRetainsPayloadAndKeyAcrossLostResponse(t *testing.T) {
	cp := &reportTestControlPlane{failNext: true}
	s := newService(&config.Config{}, cp)
	s.kernel = &fakeKernel{running: true}
	s.appliedRevision = 1
	s.tracker.Process(map[int][2]int64{7: {100, 200}}, nil, 1)

	first := s.beginReport()
	if first == nil || first.BatchID == "" {
		t.Fatal("expected a report batch")
	}
	if err := cp.Report(*first); err == nil {
		t.Fatal("expected the simulated response loss")
	}
	// New traffic arrives while the old response is unknown. beginReport must
	// return the exact old batch so the panel's idempotency key remains valid.
	s.tracker.Process(map[int][2]int64{7: {150, 250}}, nil, 1)
	s.appliedRevision = 2
	retry := s.beginReport()
	if retry.BatchID != first.BatchID || retry.OccurredAt != first.OccurredAt {
		t.Fatalf("retry identity changed: first=%+v retry=%+v", first, retry)
	}
	if retry.Traffic[7] != first.Traffic[7] {
		t.Fatalf("retry traffic changed: first=%v retry=%v", first.Traffic, retry.Traffic)
	}
	if retry.AppliedRevision != 1 {
		t.Fatal("report retry changed the captured applied revision")
	}
	// Once the old batch is accepted, the next call creates a new identity and
	// includes traffic accumulated after the original flush.
	cp.failNext = false
	if err := cp.Report(*retry); err != nil {
		t.Fatal(err)
	}
	s.completeReport(retry.BatchID)
	next := s.beginReport()
	if next.BatchID == first.BatchID {
		t.Fatal("next report reused completed batch id")
	}
	if next.AppliedRevision != 2 {
		t.Fatal("new report did not capture current applied revision")
	}
	if next.Traffic[7] != [2]int64{50, 50} {
		t.Fatalf("next traffic = %v, want [50 50]", next.Traffic)
	}
}

func TestShutdownSendsFinalKernelCountersAfterPendingBatch(t *testing.T) {
	cp := &reportTestControlPlane{}
	s := newService(&config.Config{}, cp)
	s.kernel = &fakeKernel{running: true, traffic: map[int][2]int64{7: {175, 260}}}
	s.tracker.Process(map[int][2]int64{7: {100, 200}}, nil, 0)
	pending := s.beginReport()

	s.pushReportSync()
	reports := cp.snapshotReports()
	if len(reports) != 2 || reports[0].BatchID != pending.BatchID || reports[0].Traffic[7] != [2]int64{100, 200} {
		t.Fatalf("pending report delivery = %+v", reports)
	}
	if reports[1].BatchID == pending.BatchID || reports[1].Traffic[7] != [2]int64{75, 60} {
		t.Fatalf("final report = %+v", reports[1])
	}
}

type fakeKernel struct {
	running bool
	traffic map[int][2]int64

	startErr  error
	reloadErr error
	updateErr error
	addErr    error

	startCalls  int
	reloadCalls int
	updateCalls int
	addCalls    int
	removeCalls int
	startUsers  []model.UserSpec

	onUpdateUsers func([]model.UserSpec)
	onAddUsers    func([]model.UserSpec)
	onRemoveUsers func([]model.UserSpec)

	speedLimitFunc  func(string) *rate.Limiter
	deviceLimitFunc func(string) (int, bool)
}

func (f *fakeKernel) Name() string                      { return "fake" }
func (f *fakeKernel) Protocols() []string               { return []string{"vless"} }
func (f *fakeKernel) Capabilities() kernel.Capabilities { return kernel.Capabilities{} }
func (f *fakeKernel) Start(nodeConfig *model.NodeSpec, users []model.UserSpec, tls kernel.TLSCert) error {
	_, _ = nodeConfig, tls
	f.startCalls++
	f.startUsers = append([]model.UserSpec(nil), users...)
	if f.startErr != nil {
		return f.startErr
	}
	f.running = true
	return nil
}
func (f *fakeKernel) Stop()           { f.running = false }
func (f *fakeKernel) IsRunning() bool { return f.running }
func (f *fakeKernel) Reload(nodeConfig *model.NodeSpec, users []model.UserSpec, tls kernel.TLSCert) error {
	_, _, _ = nodeConfig, users, tls
	f.reloadCalls++
	return f.reloadErr
}
func (f *fakeKernel) AddUsers(users []model.UserSpec) (int, error) {
	f.addCalls++
	if f.onAddUsers != nil {
		f.onAddUsers(users)
	}
	if f.addErr != nil {
		return 0, f.addErr
	}
	return len(users), nil
}
func (f *fakeKernel) RemoveUsers(users []model.UserSpec) (int, error) {
	f.removeCalls++
	if f.onRemoveUsers != nil {
		f.onRemoveUsers(users)
	}
	return len(users), nil
}
func (f *fakeKernel) UpdateUsers(users []model.UserSpec) (int, int, error) {
	f.updateCalls++
	if f.onUpdateUsers != nil {
		f.onUpdateUsers(users)
	}
	if f.updateErr != nil {
		return 0, 0, f.updateErr
	}
	return len(users), 0, nil
}
func (f *fakeKernel) GetUserTraffic(ctx context.Context) (map[int][2]int64, map[int]map[string]bool, int, error) {
	_ = ctx
	return f.traffic, nil, 0, nil
}
func (f *fakeKernel) CloseConnection(ctx context.Context, connID string) error {
	_, _ = ctx, connID
	return nil
}
func (f *fakeKernel) CloseUserConnections(ctx context.Context, uuid string) error {
	_, _ = ctx, uuid
	return nil
}
func (f *fakeKernel) SetSpeedLimitFunc(fn func(uuid string) *rate.Limiter) { f.speedLimitFunc = fn }
func (f *fakeKernel) SetDeviceLimitFunc(fn func(uuid string) (int, bool))  { f.deviceLimitFunc = fn }
func (f *fakeKernel) UpdateGlobalDevices(users map[int][]string)           { _ = users }
func (f *fakeKernel) ClearGlobalDevices()                                  {}

func newTestService(k *fakeKernel) *Service {
	sharedLimiter := limiter.New()
	s := &Service{
		kernel:       k,
		limiter:      sharedLimiter,
		speedTracker: limiter.NewSpeedTracker(sharedLimiter),
		cert:         cert.NewManager(config.CertConfig{}),
	}
	k.SetSpeedLimitFunc(s.speedTracker.GetLimiter)
	k.SetDeviceLimitFunc(s.limiter.GetDeviceLimitByUUID)
	return s
}

func TestApplyUserUpdatePreparesLimiterBeforeKernelUpdate(t *testing.T) {
	k := &fakeKernel{running: true}
	s := newTestService(k)
	s.lastConfig = &model.NodeSpec{Protocol: "vless"}
	oldUsers := []model.UserSpec{{ID: 1, UUID: "uuid-old", SpeedLimit: 4}}
	s.updateUserState(oldUsers)

	newUsers := []model.UserSpec{{ID: 2, UUID: "uuid-new", SpeedLimit: 8}}
	k.onUpdateUsers = func(users []model.UserSpec) {
		if len(users) != 1 || users[0].UUID != "uuid-new" {
			t.Fatalf("unexpected users passed to UpdateUsers: %#v", users)
		}
		if got := k.speedLimitFunc("uuid-new"); got == nil {
			t.Fatal("expected new user's limiter to be visible before kernel UpdateUsers")
		}
	}

	s.applyUserUpdate(context.Background(), newUsers, computeUserHash(newUsers))

	if got := k.updateCalls; got != 1 {
		t.Fatalf("UpdateUsers call count = %d, want 1", got)
	}
	if len(s.lastUsers) != 1 || s.lastUsers[0].UUID != "uuid-new" {
		t.Fatalf("lastUsers = %#v, want new users", s.lastUsers)
	}
	if s.speedTracker.GetLimiter("uuid-new") == nil {
		t.Fatal("expected limiter for new user after successful update")
	}
}

func TestApplyUserUpdateStartsStoppedKernelWhenFirstUsersArrive(t *testing.T) {
	k := &fakeKernel{}
	s := newTestService(k)
	s.lastConfig = &model.NodeSpec{Protocol: "vless"}
	s.updateUserState(nil)

	users := []model.UserSpec{{ID: 1, UUID: "uuid-first", SpeedLimit: 8}}
	s.applyUserUpdate(context.Background(), users, computeUserHash(users))

	if got := k.startCalls; got != 1 {
		t.Fatalf("Start call count = %d, want 1", got)
	}
	if !k.running {
		t.Fatal("expected kernel to start when the first users arrive")
	}
	if got := k.updateCalls; got != 0 {
		t.Fatalf("UpdateUsers call count = %d, want 0", got)
	}
	if len(k.startUsers) != 1 || k.startUsers[0].UUID != "uuid-first" {
		t.Fatalf("Start users = %#v, want first user", k.startUsers)
	}
	if len(s.lastUsers) != 1 || s.lastUsers[0].UUID != "uuid-first" {
		t.Fatalf("lastUsers = %#v, want first user", s.lastUsers)
	}
	if s.speedTracker.GetLimiter("uuid-first") == nil {
		t.Fatal("expected limiter for the first user after startup")
	}
}

func TestApplyUserUpdateRestoresStateWhenKernelAndRestartFail(t *testing.T) {
	k := &fakeKernel{
		running:   true,
		updateErr: errors.New("update failed"),
		startErr:  errors.New("restart failed"),
	}
	s := newTestService(k)
	s.lastConfig = &model.NodeSpec{Protocol: "vless"}
	oldUsers := []model.UserSpec{{ID: 1, UUID: "uuid-old", SpeedLimit: 4}}
	s.updateUserState(oldUsers)
	oldHash := s.lastUserHash

	newUsers := []model.UserSpec{{ID: 2, UUID: "uuid-new", SpeedLimit: 8}}
	s.applyUserUpdate(context.Background(), newUsers, computeUserHash(newUsers))

	if got := k.startCalls; got != 1 {
		t.Fatalf("Start call count = %d, want 1", got)
	}
	if len(s.lastUsers) != 1 || s.lastUsers[0].UUID != "uuid-old" {
		t.Fatalf("lastUsers = %#v, want restored old users", s.lastUsers)
	}
	if s.lastUserHash != oldHash {
		t.Fatalf("lastUserHash = %q, want %q", s.lastUserHash, oldHash)
	}
	if s.speedTracker.GetLimiter("uuid-old") == nil {
		t.Fatal("expected old limiter to be restored after rollback")
	}
	if s.speedTracker.GetLimiter("uuid-new") != nil {
		t.Fatal("expected new limiter to be removed after rollback")
	}
}

func TestApplyUserDeltaAddPreparesLimiterBeforeKernelUpdate(t *testing.T) {
	k := &fakeKernel{running: true}
	s := newTestService(k)
	s.lastConfig = &model.NodeSpec{Protocol: "vless"}
	oldUsers := []model.UserSpec{{ID: 1, UUID: "uuid-old", SpeedLimit: 4}}
	s.updateUserState(oldUsers)

	delta := []model.UserSpec{{ID: 2, UUID: "uuid-new", SpeedLimit: 8}}
	k.onAddUsers = func(users []model.UserSpec) {
		if len(users) != 1 || users[0].UUID != "uuid-new" {
			t.Fatalf("unexpected users passed to AddUsers: %#v", users)
		}
		if got := k.speedLimitFunc("uuid-new"); got == nil {
			t.Fatal("expected delta user's limiter to be visible before kernel AddUsers")
		}
	}

	s.applyUserDelta(context.Background(), "add", delta)

	if got := k.addCalls; got != 1 {
		t.Fatalf("AddUsers call count = %d, want 1", got)
	}
	if s.speedTracker.GetLimiter("uuid-new") == nil {
		t.Fatal("expected limiter for delta-added user after successful update")
	}
}

func TestValidateNodeRuntimeRejectsUnsupportedDNSProvider(t *testing.T) {
	cfg := &config.Config{Kernel: config.KernelConfig{Type: "singbox"}}
	err := validateNodeRuntime(cfg, []string{"http"}, &model.NodeSpec{
		Protocol: "http",
		CertConfig: &config.CertConfig{
			CertMode:    "dns",
			DNSProvider: "3123123",
			Domain:      "example.com",
		},
	}, kernel.TLSCert{CertPEM: []byte("CERT"), KeyPEM: []byte("KEY")})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if err.Error() == "" {
		t.Fatal("expected non-empty error")
	}
	if got := err.Error(); !strings.HasPrefix(got, `unsupported cert_config.dns_provider "3123123" (supported: `) {
		t.Fatalf("unexpected error: %v", got)
	}
}

func TestValidateNodeRuntimeAllowsSelfManagedTLSBeforeFilesExist(t *testing.T) {
	cfg := &config.Config{Kernel: config.KernelConfig{Type: "singbox"}}
	err := validateNodeRuntime(cfg, []string{"anytls", "hysteria"}, &model.NodeSpec{
		Protocol: "anytls",
		CertConfig: &config.CertConfig{
			CertMode: "self",
			Domain:   "example.com",
		},
	}, kernel.TLSCert{})
	if err != nil {
		t.Fatalf("expected self-managed TLS config to pass validation, got %v", err)
	}
}

func TestValidateNodeRuntimeAllowsSingboxRealityWithRequiredFields(t *testing.T) {
	cfg := &config.Config{Kernel: config.KernelConfig{Type: "singbox"}}
	err := validateNodeRuntime(cfg, []string{"vless"}, &model.NodeSpec{
		Protocol: "vless",
		TLS:      2,
		TLSSettings: map[string]any{
			"private_key": "test-key",
			"server_name": "example.com",
		},
	}, kernel.TLSCert{CertPEM: []byte("CERT"), KeyPEM: []byte("KEY")})
	if err != nil {
		t.Fatalf("expected sing-box reality validation to pass, got %v", err)
	}
}

func TestValidateNodeRuntimeRejectsRealityWithoutTLSSettings(t *testing.T) {
	cfg := &config.Config{Kernel: config.KernelConfig{Type: "singbox"}}
	err := validateNodeRuntime(cfg, []string{"vless"}, &model.NodeSpec{
		Protocol: "vless",
		TLS:      2,
	}, kernel.TLSCert{CertPEM: []byte("CERT"), KeyPEM: []byte("KEY")})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if got := err.Error(); got != "reality tls requires tls_settings" {
		t.Fatalf("unexpected error: %v", got)
	}
}

func TestValidateNodeRuntimeRejectsRealityWithoutPrivateKey(t *testing.T) {
	cfg := &config.Config{Kernel: config.KernelConfig{Type: "singbox"}}
	err := validateNodeRuntime(cfg, []string{"vless"}, &model.NodeSpec{
		Protocol: "vless",
		TLS:      2,
		TLSSettings: map[string]any{
			"server_name": "example.com",
		},
	}, kernel.TLSCert{CertPEM: []byte("CERT"), KeyPEM: []byte("KEY")})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if got := err.Error(); got != "reality tls requires tls_settings.private_key" {
		t.Fatalf("unexpected error: %v", got)
	}
}

func TestValidateNodeRuntimeRejectsRealityWithoutServerNameOrDest(t *testing.T) {
	cfg := &config.Config{Kernel: config.KernelConfig{Type: "singbox"}}
	err := validateNodeRuntime(cfg, []string{"vless"}, &model.NodeSpec{
		Protocol: "vless",
		TLS:      2,
		TLSSettings: map[string]any{
			"private_key": "test-key",
		},
	}, kernel.TLSCert{CertPEM: []byte("CERT"), KeyPEM: []byte("KEY")})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if got := err.Error(); got != "reality tls requires tls_settings.server_name or tls_settings.dest" {
		t.Fatalf("unexpected error: %v", got)
	}
}

func TestTrafficJournalReplaysConfirmedAndBufferedBytesExactlyOnce(t *testing.T) {
	dir := t.TempDir()
	open := func() *Service {
		cp := &reportTestControlPlane{}
		s := newService(&config.Config{}, cp)
		s.reportFile = filepath.Join(dir, "traffic.json")
		s.kernel = &fakeKernel{running: true}
		return s
	}
	old := open()
	old.tracker.Process(map[int][2]int64{9: {10, 12}}, nil, 1)
	first := old.beginReport()
	// The Hub committed this POST but its acknowledgement was lost.
	receipts := map[string]bool{first.BatchID: true}
	up, down := int64(10), int64(12)
	for _, v := range [][2]int64{{15, 16}, {17, 20}} {
		old.tracker.Process(map[int][2]int64{9: v}, nil, 1)
		if retry := old.beginReport(); retry.BatchID != first.BatchID || !reflect.DeepEqual(retry.Traffic, first.Traffic) {
			t.Fatal("in-flight batch changed")
		}
	}
	fi, err := os.Stat(old.reportFile)
	if err != nil || fi.Mode().Perm() != 0600 {
		t.Fatal("journal missing or exposed")
	}
	for i := 0; i < 2; i++ {
		s := open() // restart both before and after the first ACK
		batch := s.beginReport()
		if batch == nil {
			t.Fatal("missing restored batch")
		}
		if !receipts[batch.BatchID] {
			receipts[batch.BatchID] = true
			up += batch.Traffic[9][0]
			down += batch.Traffic[9][1]
		}
		if !s.completeReport(batch.BatchID) {
			t.Fatal("acknowledgement was not persisted")
		}
	}
	if up != 17 || down != 20 || len(receipts) != 2 {
		t.Fatalf("replayed traffic %d/%d in %d receipts", up, down, len(receipts))
	}
	if _, err = os.Stat(old.reportFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("confirmed batch remains")
	}
}

func TestTrafficJournalWriteFailurePreservesCounters(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("occupied"), 0600); err != nil {
		t.Fatal(err)
	}
	s := newService(&config.Config{}, &reportTestControlPlane{})
	s.kernel = &fakeKernel{running: true}
	s.reportFile = filepath.Join(dir, "traffic")
	if err := s.loadReportJournal(); err != nil {
		t.Fatal(err)
	}
	s.reportFile = filepath.Join(blocker, "traffic")
	s.tracker.Process(map[int][2]int64{7: {11, 19}}, nil, 1)
	if s.beginReport() != nil || !s.tracker.HasTraffic() {
		t.Fatal("failed checkpoint consumed counters")
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	if b := s.beginReport(); b == nil || b.Traffic[7] != [2]int64{11, 19} {
		t.Fatal("disk recovery lost traffic")
	}
}
