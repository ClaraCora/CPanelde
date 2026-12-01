package deviceplatform

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ClaraCora/CPanelde/internal/config"
	"github.com/ClaraCora/CPanelde/internal/controlplane"
	"github.com/ClaraCora/CPanelde/internal/model"
	"github.com/ClaraCora/CPanelde/internal/monitor"
	"github.com/ClaraCora/CPanelde/internal/nlog"
	"github.com/ClaraCora/CPanelde/internal/platformclient"
	"github.com/ClaraCora/CPanelde/internal/service"
)

type nodeHandle struct {
	cancel     context.CancelFunc
	done       chan struct{}
	node       platformclient.Node
	kernelType string
}

type Orchestrator struct {
	cfg     *config.Config
	version string
	client  *platformclient.Client
	stream  *platformclient.Stream
	initErr error

	mu       sync.Mutex
	nodes    map[int]*nodeHandle
	statuses map[int]chan<- controlplane.StatusChange
	stopping bool

	runCtx            context.Context
	pushInterval      int
	pullInterval      int
	heartbeatInterval time.Duration
	cursor            atomic.Int64
	scheduleUpgrade   func(context.Context, string, string, string) error
	upgradeStatePath  string
}

func New(cfg *config.Config, version string) *Orchestrator {
	client := platformclient.New(cfg.Control.URL, cfg.Control.Token, cfg.Control.MachineID)
	initErr := platformclient.ValidateControlEndpoint(cfg.Control.URL)
	identityPath := filepath.Join(cfg.Kernel.ConfigDir, "agent-v2-identity.json")
	panelPublicKey := strings.TrimSpace(cfg.Control.PanelPublicKey)
	if initErr == nil && panelPublicKey == "" {
		panelPublicKey, initErr = platformclient.StoredV2PanelPublicKey(identityPath)
	}
	if initErr == nil && panelPublicKey != "" {
		initErr = client.EnableV2(panelPublicKey, identityPath)
		cfg.Control.PanelPublicKey = panelPublicKey
		client.SetEnrollmentCleanup(cfg.ForgetEnrollmentToken)
	}
	return &Orchestrator{
		cfg: cfg, version: version, client: client, initErr: initErr,
		nodes: make(map[int]*nodeHandle), statuses: make(map[int]chan<- controlplane.StatusChange),
		scheduleUpgrade: func(ctx context.Context, taskID, targetVersion, statePath string) error {
			return scheduleAgentUpgrade(ctx, taskID, targetVersion, statePath, cfg.Control.URL)
		},
		upgradeStatePath: upgradeStatePath(cfg.Kernel.ConfigDir),
	}
}

func (o *Orchestrator) Run(ctx context.Context) error {
	if o.initErr != nil {
		return fmt.Errorf("initialize encrypted device platform client: %w", o.initErr)
	}
	ctx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	o.runCtx = ctx
	handshake, err := o.client.Handshake(ctx)
	if err != nil {
		return fmt.Errorf("device platform handshake: %w", err)
	}
	if o.client.V2Credentials() == nil && strings.TrimSpace(handshake.Security.PanelPublicKey) != "" {
		identityPath := filepath.Join(o.cfg.Kernel.ConfigDir, "agent-v2-identity.json")
		if err := o.client.EnableV2(handshake.Security.PanelPublicKey, identityPath); err != nil {
			return fmt.Errorf("enable encrypted device platform client: %w", err)
		}
		o.cfg.Control.PanelPublicKey = handshake.Security.PanelPublicKey
		o.client.SetEnrollmentCleanup(o.cfg.ForgetEnrollmentToken)
		handshake, err = o.client.Handshake(ctx)
		if err != nil {
			return fmt.Errorf("device platform V2 handshake: %w", err)
		}
	}
	o.applyIntervals(handshake)
	// A previous upgrade may have restarted this process before its result could
	// be sent. Retry that result before normal command processing begins.
	o.reportPendingUpgrade(ctx)
	if err := o.advanceCursor(handshake.Cursor); err != nil {
		return fmt.Errorf("device platform handshake cursor: %w", err)
	}
	if handshake.Stream.Enabled && handshake.Stream.URL != "" {
		o.stream = platformclient.NewStream(
			handshake.Stream.URL, o.cfg.Control.Token,
			time.Duration(o.cfg.WS.BackoffInitial)*time.Second,
			time.Duration(o.cfg.WS.BackoffMax)*time.Second,
			o.onEvent, o.onStreamStatus,
		).SetMachineID(o.cfg.Control.MachineID)
		if credentials := o.client.V2Credentials(); credentials != nil {
			if err := o.stream.EnableV2(credentials, time.Duration(o.cfg.WS.HandshakeTimeout)*time.Second); err != nil {
				return fmt.Errorf("initialize encrypted device platform stream: %w", err)
			}
		}
		go o.stream.Run(ctx)
	}

	nodes, err := o.client.Nodes(ctx)
	if err != nil {
		return fmt.Errorf("device platform initial node discovery: %w", err)
	}
	heartbeatDone := make(chan struct{})
	go func() {
		defer close(heartbeatDone)
		ticker := time.NewTicker(o.heartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				o.reportPendingUpgrade(ctx)
				o.sendHeartbeat(ctx)
			}
		}
	}()
	defer func() { cancelRun(); <-heartbeatDone }()
	for _, node := range nodes.Nodes {
		o.startNode(ctx, node)
	}
	nlog.Core().Info("device platform connected", "machine_id", handshake.Machine.ID, "machine_name", handshake.Machine.Name, "nodes", len(nodes.Nodes))

	discoveryTicker := time.NewTicker(time.Duration(o.pullInterval) * time.Second)
	defer discoveryTicker.Stop()
	defer o.stopAll()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-discoveryTicker.C:
			o.rediscover(ctx)
			o.pullChanges(ctx)
		}
	}
}

func (o *Orchestrator) startNode(ctx context.Context, node platformclient.Node) {
	if ctx.Err() != nil {
		return
	}
	nodeCfg := o.cfg.ExpandDevicePlatformNode(node.ID, node.Type)
	if spec, err := o.client.NodeSpec(ctx, node.ID); err == nil {
		kernelType := strings.ToLower(strings.TrimSpace(spec.KernelType))
		if kernelType == "" {
			kernelType = nodeCfg.Kernel.Type
		}
		nodeCfg.Kernel.Type = model.ResolveKernelForTransport(spec.Transport(), kernelType)
	} else {
		nlog.Core().Warn("device platform node preflight failed", "node_id", node.ID, "error", err)
	}
	o.mu.Lock()
	if o.stopping {
		o.mu.Unlock()
		return
	}
	if _, exists := o.nodes[node.ID]; exists {
		o.mu.Unlock()
		return
	}
	nodeCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	o.nodes[node.ID] = &nodeHandle{cancel: cancel, done: done, node: node, kernelType: nodeCfg.Kernel.Type}
	o.mu.Unlock()

	var push controlplane.PushClient
	if o.stream != nil {
		push = &nodePush{stream: o.stream}
	}
	registerFn := func(statuses chan<- controlplane.StatusChange) *controlplane.NodeMailbox {
		o.mu.Lock()
		o.statuses[node.ID] = statuses
		o.mu.Unlock()
		return nil
	}
	cp := controlplane.NewDevicePlatformControlPlane(
		o.client, node.ID, nodeCfg.Kernel, o.pushInterval, o.pullInterval, push, registerFn,
	)
	svc := service.NewWithControlPlane(nodeCfg, cp)
	nlog.Core().Info("device platform starting node", "node_id", node.ID, "type", node.Type, "name", node.Name, "kernel", nodeCfg.Kernel.Type)

	go func() {
		defer close(done)
		defer func() {
			o.mu.Lock()
			if current, ok := o.nodes[node.ID]; ok && current.done == done {
				delete(o.nodes, node.ID)
				delete(o.statuses, node.ID)
			}
			o.mu.Unlock()
		}()
		if err := svc.Run(nodeCtx); err != nil {
			nlog.Core().Error("device platform node exited", "node_id", node.ID, "error", err)
		}
	}()
}

func (o *Orchestrator) stopNode(nodeID int, handle *nodeHandle) bool {
	if handle == nil {
		return true
	}
	o.mu.Lock()
	if current, ok := o.nodes[nodeID]; ok && current == handle {
		delete(o.nodes, nodeID)
		delete(o.statuses, nodeID)
	}
	o.mu.Unlock()
	handle.cancel()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case <-handle.done:
		return true
	case <-timer.C:
		nlog.Core().Warn("node is still stopping", "node_id", nodeID)
		return false
	}
}

func (o *Orchestrator) stopAll() {
	o.mu.Lock()
	o.stopping = true
	handles := make([]*nodeHandle, 0, len(o.nodes))
	for nodeID, handle := range o.nodes {
		handles = append(handles, handle)
		handle.cancel()
		delete(o.nodes, nodeID)
		delete(o.statuses, nodeID)
	}
	o.mu.Unlock()
	for _, handle := range handles {
		<-handle.done
	}
}

func (o *Orchestrator) rediscover(ctx context.Context) {
	if ctx == nil || ctx.Err() != nil {
		return
	}
	response, err := o.client.Nodes(ctx)
	if err != nil {
		nlog.Core().Warn("device platform node discovery failed", "error", err)
		return
	}
	wanted := make(map[int]platformclient.Node, len(response.Nodes))
	for _, node := range response.Nodes {
		wanted[node.ID] = node
	}
	o.mu.Lock()
	remove, start := diffNodes(o.nodes, wanted)
	stopping := make(map[int]*nodeHandle, len(remove))
	for _, id := range remove {
		stopping[id] = o.nodes[id]
	}
	o.mu.Unlock()
	for _, nodeID := range remove {
		o.stopNode(nodeID, stopping[nodeID])
	}
	for _, node := range start {
		o.startNode(ctx, node)
	}
}

func (o *Orchestrator) pullChanges(ctx context.Context) {
	changes, err := o.client.Changes(ctx, o.currentCursor())
	if err != nil {
		nlog.Core().Warn("device platform change pull failed", "error", err)
		return
	}
	for _, change := range changes.Changes {
		o.handleChange(change.Type, changeNodeID(change.NodeID, change.Data))
	}
	if err := o.advanceCursor(changes.NextCursor); err != nil {
		nlog.Core().Warn("device platform returned invalid change cursor", "cursor", changes.NextCursor, "error", err)
	}
}

func (o *Orchestrator) onEvent(event platformclient.Event) {
	if strings.HasPrefix(event.ID, "chg_") {
		if err := o.advanceCursor(strings.TrimPrefix(event.ID, "chg_")); err != nil {
			nlog.Core().Warn("device platform stream returned invalid cursor", "event_id", event.ID, "error", err)
		}
	}
	o.handleChange(event.Type, event.NodeID())
}

func (o *Orchestrator) currentCursor() string {
	return strconv.FormatInt(o.cursor.Load(), 10)
}

func (o *Orchestrator) advanceCursor(candidate string) error {
	value, err := strconv.ParseInt(strings.TrimSpace(candidate), 10, 64)
	if err != nil || value < 0 {
		return fmt.Errorf("invalid cursor %q", candidate)
	}
	for {
		current := o.cursor.Load()
		if value <= current {
			return nil
		}
		if o.cursor.CompareAndSwap(current, value) {
			return nil
		}
	}
}

func diffNodes(current map[int]*nodeHandle, wanted map[int]platformclient.Node) (remove []int, start []platformclient.Node) {
	for nodeID := range current {
		if _, ok := wanted[nodeID]; !ok {
			remove = append(remove, nodeID)
		}
	}
	for nodeID, node := range wanted {
		if _, ok := current[nodeID]; !ok {
			start = append(start, node)
		}
	}
	return remove, start
}

func (o *Orchestrator) handleChange(eventType string, nodeID int) {
	switch eventType {
	case "machine.nodes.replace":
		go o.rediscover(o.runCtx)
	case "agent.command.sync":
		go o.rediscover(o.runCtx)
		o.broadcast(controlplane.StatusChange{Connected: o.stream != nil && o.stream.IsConnected(), NeedsResync: true})
	case "node.spec.replace":
		o.mu.Lock()
		handle := o.nodes[nodeID]
		o.mu.Unlock()
		if o.client == nil || handle == nil {
			o.notifyNode(nodeID, controlplane.StatusChange{Connected: o.stream != nil && o.stream.IsConnected(), NeedsResync: true})
		} else {
			go o.reconcileNodeSpec(nodeID)
		}
	case "node.members.replace", "node.members.patch", "node.devices.replace":
		o.notifyNode(nodeID, controlplane.StatusChange{Connected: o.stream != nil && o.stream.IsConnected(), NeedsResync: true})
	}
}

func (o *Orchestrator) reconcileNodeSpec(nodeID int) {
	ctx := o.runCtx
	if ctx == nil || ctx.Err() != nil {
		return
	}
	o.mu.Lock()
	handle := o.nodes[nodeID]
	o.mu.Unlock()
	if handle == nil {
		return
	}
	spec, err := o.client.NodeSpec(ctx, nodeID)
	if err != nil {
		nlog.Core().Warn("device platform node spec reconciliation failed", "node_id", nodeID, "error", err)
		o.notifyNode(nodeID, controlplane.StatusChange{Connected: o.stream != nil && o.stream.IsConnected(), NeedsResync: true})
		return
	}
	nodeCfg := o.cfg.ExpandDevicePlatformNode(handle.node.ID, handle.node.Type)
	desiredKernel := strings.ToLower(strings.TrimSpace(spec.KernelType))
	if desiredKernel == "" {
		desiredKernel = nodeCfg.Kernel.Type
	}
	desiredKernel = model.ResolveKernelForTransport(spec.Transport(), desiredKernel)
	if desiredKernel == handle.kernelType {
		o.notifyNode(nodeID, controlplane.StatusChange{Connected: o.stream != nil && o.stream.IsConnected(), NeedsResync: true})
		return
	}
	o.mu.Lock()
	if o.nodes[nodeID] != handle {
		o.mu.Unlock()
		return
	}
	o.mu.Unlock()
	nlog.Core().Info("device platform node kernel changed, restarting node", "node_id", nodeID, "old", handle.kernelType, "new", desiredKernel)
	if o.stopNode(nodeID, handle) {
		o.startNode(ctx, handle.node)
	} // Discovery retries once a slow old instance has exited.
}

func (o *Orchestrator) onStreamStatus(connected bool) {
	o.broadcast(controlplane.StatusChange{Connected: connected, NeedsResync: connected})
}

func (o *Orchestrator) notifyNode(nodeID int, change controlplane.StatusChange) {
	o.mu.Lock()
	status := o.statuses[nodeID]
	o.mu.Unlock()
	if status == nil {
		return
	}
	select {
	case status <- change:
	default:
	}
}

func (o *Orchestrator) broadcast(change controlplane.StatusChange) {
	o.mu.Lock()
	statuses := make([]chan<- controlplane.StatusChange, 0, len(o.statuses))
	for _, status := range o.statuses {
		statuses = append(statuses, status)
	}
	o.mu.Unlock()
	for _, status := range statuses {
		select {
		case status <- change:
		default:
		}
	}
}

func (o *Orchestrator) sendHeartbeat(ctx context.Context) {
	metrics := monitor.Collect()
	capabilities := map[string]any{"machine_mode": true, "dynamic_nodes": true, "upgrade_redelivery": true, "protocol_version": o.client.ProtocolVersion()}
	if state, err := loadUpgradeState(o.upgradeStatePath); err == nil {
		capabilities["pending_upgrade_task"] = state.TaskID
	}
	response, err := o.client.SendHeartbeat(ctx, platformclient.Heartbeat{
		Version: o.version, Kernel: o.cfg.Kernel.Type,
		Capabilities: capabilities,
		Metrics: map[string]any{
			"cpu":  metrics.CPU,
			"mem":  map[string]uint64{"total": metrics.MemTotal, "used": metrics.MemUsed},
			"swap": map[string]uint64{"total": metrics.SwapTotal, "used": metrics.SwapUsed},
			"disk": map[string]uint64{"total": metrics.DiskTotal, "used": metrics.DiskUsed},
			"net":  map[string]float64{"in_speed": metrics.NetInSpeed, "out_speed": metrics.NetOutSpeed},
		},
	})
	if err != nil {
		nlog.Core().Warn("device platform heartbeat failed", "error", err)
		return
	}
	o.handleCommands(ctx, response.Commands)
}

func (o *Orchestrator) handleCommands(ctx context.Context, commands []platformclient.AgentCommand) {
	for _, command := range commands {
		switch command.Type {
		case "agent.upgrade":
			if strings.TrimSpace(command.ID) == "" {
				nlog.Core().Error("Agent upgrade command has no task id")
				continue
			}
			if o.upgradeAlreadyReceived(ctx, command.ID) {
				continue
			}
			// ACK is sent before scheduling because scheduling is detached and may
			// stop this process. A persisted state lets the replacement process
			// finish the lifecycle if the response is lost during restart.
			if err := o.persistUpgradeState(command.ID, command.TargetVersion, "acknowledged", ""); err != nil {
				nlog.Core().Error("persist Agent upgrade state", "task_id", command.ID, "error", err)
				o.failUpgrade(ctx, command.ID, "could not persist Agent upgrade state")
				continue
			}
			if err := o.sendUpgradeResult(ctx, command.ID, "acknowledged", "", ""); err != nil {
				nlog.Core().Warn("acknowledge Agent upgrade", "task_id", command.ID, "error", err)
			}
			if o.scheduleUpgrade == nil {
				nlog.Core().Error("Agent upgrade scheduler is unavailable", "task_id", command.ID)
				o.failUpgrade(ctx, command.ID, "Agent upgrade scheduler is unavailable")
				continue
			}
			if err := o.scheduleUpgrade(ctx, command.ID, command.TargetVersion, o.upgradeStatePath); err != nil {
				if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
					nlog.Core().Warn("upgrade scheduling outcome pending", "task_id", command.ID)
					continue
				}
				nlog.Core().Error("schedule Agent upgrade", "task_id", command.ID, "error", err)
				o.failUpgrade(ctx, command.ID, err.Error())
				continue
			}
			nlog.Core().Info("Agent upgrade scheduled", "task_id", command.ID, "target_version", command.TargetVersion)
		default:
			nlog.Core().Warn("unsupported Agent command", "task_id", command.ID, "type", command.Type)
		}
	}
}

// Heartbeat responses are consumed serially. A persisted active task, or the
// receipt for the last task already accepted by the Hub, survives an Agent restart.
func (o *Orchestrator) upgradeAlreadyReceived(ctx context.Context, task string) bool {
	state, err := loadUpgradeState(o.upgradeStatePath)
	if err == nil {
		if state.TaskID != task {
			_ = o.sendUpgradeResult(ctx, task, "failed", o.version, "another Agent upgrade is still pending")
			return true
		}
		o.reportPendingUpgrade(ctx)
		return true
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		nlog.Core().Warn("cannot verify existing Agent upgrade state", "error", err)
		return true
	}
	last, err := loadUpgradeState(o.upgradeStatePath + ".reported")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		nlog.Core().Warn("cannot verify prior Agent upgrade receipt", "error", err)
		return true
	}
	return err == nil && last.TaskID == task
}

func (o *Orchestrator) finishUpgradeReport() {
	// Keep the terminal delivery receipt while freeing the active task slot.
	if err := os.Rename(o.upgradeStatePath, o.upgradeStatePath+".reported"); err != nil {
		nlog.Core().Warn("retain Agent upgrade receipt", "error", err)
		return
	}
	_ = os.Remove(upgradeResultPath(o.upgradeStatePath))
	_ = os.Remove(upgradeErrorPath(upgradeResultPath(o.upgradeStatePath)))
}

func (o *Orchestrator) persistUpgradeState(taskID, targetVersion, status, message string) error {
	return saveUpgradeState(o.upgradeStatePath, upgradeState{TaskID: taskID, TargetVersion: targetVersion, Status: status, Error: message})
}

func (o *Orchestrator) sendUpgradeResult(ctx context.Context, taskID, status, version, message string) error {
	if o.client == nil {
		return errors.New("device platform client is unavailable")
	}
	resultCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	err := o.client.SendUpgradeResult(resultCtx, taskID, status, version, message)
	var response *platformclient.APIError
	if status != "acknowledged" && errors.As(err, &response) && response.Status == http.StatusNotFound &&
		(response.Code == "RESOURCE_NOT_FOUND" || response.Code == "bcz") {
		// A manual retry may have replaced this task. A terminal result for
		// that superseded ID can no longer be recorded in the command slot.
		return nil
	}
	return err
}

func (o *Orchestrator) failUpgrade(ctx context.Context, taskID, message string) {
	if state, err := loadUpgradeState(o.upgradeStatePath); err == nil && state.TaskID == taskID {
		if err := o.persistUpgradeState(taskID, state.TargetVersion, "failed", message); err != nil {
			nlog.Core().Warn("persist upgrade failure", "task_id", taskID, "error", err)
		}
	}
	if err := o.sendUpgradeResult(ctx, taskID, "failed", o.version, message); err != nil {
		nlog.Core().Warn("report Agent upgrade failure", "task_id", taskID, "error", err)
		return
	}
	if state, err := loadUpgradeState(o.upgradeStatePath); err == nil && state.TaskID == taskID {
		o.finishUpgradeReport()
	}
}

func classifyUpgradeResult(state upgradeState, result upgradeResult, currentVersion string) (string, string) {
	status := result.Status
	message := ""
	if status == "succeeded" && state.TargetVersion != "" && !targetVersionMatches(currentVersion, state.TargetVersion) {
		return "failed", fmt.Sprintf("Agent reported version %q, target was %q", currentVersion, state.TargetVersion)
	}
	if status == "failed" {
		message = strings.TrimSpace(result.Message)
		if message == "" {
			message = fmt.Sprintf("upgrade command exited with status %d", result.Code)
		}
	}
	return status, message
}

func (o *Orchestrator) reportPendingUpgrade(ctx context.Context) {
	state, err := loadUpgradeState(o.upgradeStatePath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			nlog.Core().Warn("read Agent upgrade state", "error", err)
		}
		return
	}
	result, resultErr := loadUpgradeResult(upgradeResultPath(o.upgradeStatePath))
	if resultErr == nil && result.TaskID == state.TaskID {
		status, message := classifyUpgradeResult(state, result, o.version)
		if err := o.sendUpgradeResult(ctx, state.TaskID, status, o.version, message); err != nil {
			nlog.Core().Warn("report Agent upgrade result", "task_id", state.TaskID, "status", status, "error", err)
			return
		}
		o.finishUpgradeReport()
		return
	}
	// A result file that exists but cannot be parsed is terminal as well. Do
	// not keep retrying ACKs: report the parser error so the panel exposes the
	// actual recovery hint instead of a generic "upgrade command exited".
	if resultErr != nil && !errors.Is(resultErr, os.ErrNotExist) {
		message := fmt.Sprintf("upgrade result is unreadable: %v; inspect %s", resultErr, upgradeLogPath)
		if err := o.sendUpgradeResult(ctx, state.TaskID, "failed", o.version, message); err != nil {
			nlog.Core().Warn("report unreadable Agent upgrade result", "task_id", state.TaskID, "error", err)
			return
		}
		o.finishUpgradeReport()
		return
	}
	if state.Status == "failed" {
		if err := o.sendUpgradeResult(ctx, state.TaskID, "failed", o.version, state.Error); err != nil {
			nlog.Core().Warn("retry Agent upgrade failure", "task_id", state.TaskID, "error", err)
			return
		}
		o.finishUpgradeReport()
		return
	}
	if state.Status == "acknowledged" {
		if !state.UpdatedAt.IsZero() && time.Since(state.UpdatedAt) >= upgradePendingResultTimeout {
			running, err := upgradeProcessRunning("/proc", upgradeResultPath(o.upgradeStatePath), state.TaskID)
			if err != nil {
				nlog.Core().Warn("cannot inspect installer", "task_id", state.TaskID, "error", err)
				return
			}
			if running {
				_ = o.sendUpgradeResult(ctx, state.TaskID, "acknowledged", "", "")
				return
			}
			// The installer publishes its result before exiting.
			if finished, err := loadUpgradeResult(upgradeResultPath(o.upgradeStatePath)); err == nil && finished.TaskID == state.TaskID {
				return
			}
			message := fmt.Sprintf("upgrade did not produce a terminal result within %s; inspect %s", upgradePendingResultTimeout, upgradeLogPath)
			if err := o.sendUpgradeResult(ctx, state.TaskID, "failed", o.version, message); err != nil {
				nlog.Core().Warn("report timed out Agent upgrade", "task_id", state.TaskID, "error", err)
				return
			}
			o.finishUpgradeReport()
			return
		}
		if err := o.sendUpgradeResult(ctx, state.TaskID, "acknowledged", "", ""); err != nil {
			nlog.Core().Warn("retry Agent upgrade acknowledgement", "task_id", state.TaskID, "error", err)
		}
	}
}

func (o *Orchestrator) applyIntervals(handshake platformclient.Handshake) {
	o.pushInterval = handshake.Intervals.TelemetrySeconds
	if o.pushInterval < 10 {
		o.pushInterval = 60
	}
	o.pullInterval = handshake.Intervals.FallbackPullSeconds
	if o.pullInterval < 15 {
		o.pullInterval = 60
	}
	o.heartbeatInterval = time.Duration(handshake.Intervals.HeartbeatSeconds) * time.Second
	if o.heartbeatInterval < 5*time.Second {
		o.heartbeatInterval = 15 * time.Second
	}
}

func changeNodeID(nodeID *int, data []byte) int {
	if nodeID != nil {
		return *nodeID
	}
	return (platformclient.Event{Data: data}).NodeID()
}

type nodePush struct {
	stream *platformclient.Stream
}

func (p *nodePush) Run(ctx context.Context)                   { <-ctx.Done() }
func (p *nodePush) IsConnected() bool                         { return p.stream != nil && p.stream.IsConnected() }
func (p *nodePush) SendDeviceReport(devices map[int][]string) {}
