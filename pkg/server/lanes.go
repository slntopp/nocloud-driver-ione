package server

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/slntopp/nocloud-driver-ione/pkg/actions"
	"github.com/slntopp/nocloud-driver-ione/pkg/datas"
	one "github.com/slntopp/nocloud-driver-ione/pkg/driver"
	"github.com/slntopp/nocloud-driver-ione/pkg/ops"
	ipb "github.com/slntopp/nocloud-proto/instances"
	stpb "github.com/slntopp/nocloud-proto/states"
	statuspb "github.com/slntopp/nocloud-proto/statuses"
	"go.uber.org/zap"
	"google.golang.org/protobuf/types/known/structpb"
)

const (
	stateLoopGap = 60 * time.Second
	editLoopGap  = 20 * time.Second
)

type spLane struct {
	s       *DriverServiceServer
	sp      string
	mu      sync.Mutex
	one     *one.ONeClient
	snap    []*ipb.InstancesGroup
	log     *zap.Logger
	started bool
	slow    atomic.Int32
	vmMus   sync.Map
}

func (s *DriverServiceServer) trackMonitoring(log *zap.Logger, client *one.ONeClient, sp string, groups []*ipb.InstancesGroup) *spLane {
	v, _ := s.lanes.LoadOrStore(sp, &spLane{s: s, sp: sp})
	lane := v.(*spLane)
	lane.mu.Lock()
	lane.one = client
	lane.snap = groups
	lane.log = log
	start := !lane.started
	lane.started = true
	lane.slow.Add(1)
	lane.mu.Unlock()
	if start {
		go lane.stateLoop()
		go lane.editLoop()
	}
	return lane
}

func (l *spLane) logger() *zap.Logger {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.log == nil {
		return zap.NewNop()
	}
	return l.log
}

func (l *spLane) client() *one.ONeClient {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.one
}

func (l *spLane) groups() []*ipb.InstancesGroup {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]*ipb.InstancesGroup, len(l.snap))
	copy(out, l.snap)
	return out
}

func (l *spLane) vmMutex(uuid string) *sync.Mutex {
	v, _ := l.vmMus.LoadOrStore(uuid, &sync.Mutex{})
	return v.(*sync.Mutex)
}

func (l *spLane) tryHold(inst *ipb.Instance) func() {
	if inst.GetStatus() == statuspb.NoCloudStatus_DEL || !ops.HasVMID(inst) {
		return func() {}
	}
	mu := l.vmMutex(inst.GetUuid())
	if !mu.TryLock() {
		return nil
	}
	return mu.Unlock
}

func (l *spLane) stateLoop() {
	log := l.logger().Named("StateLoop")
	log.Info("State loop started", zap.String("sp", l.sp))
	for {
		if l.slow.Load() > 0 {
			time.Sleep(5 * time.Second)
			continue
		}
		l.statePass(log)
		time.Sleep(stateLoopGap)
	}
}

func (l *spLane) statePass(log *zap.Logger) {
	client := l.client()
	if client == nil {
		return
	}
	for _, ig := range l.groups() {
		for _, inst := range ig.GetInstances() {
			l.readPower(log, client, inst)
		}
	}
}

func (l *spLane) readPower(log *zap.Logger, client *one.ONeClient, inst *ipb.Instance) {
	if inst.GetStatus() == statuspb.NoCloudStatus_DEL || !ops.HasVMID(inst) {
		return
	}
	vmid := int(inst.GetData()["vmid"].GetNumberValue())
	if vmid == 0 {
		return
	}
	mu := l.vmMutex(inst.GetUuid())
	if !mu.TryLock() {
		return
	}
	defer mu.Unlock()
	state, stateStr, lcm, lcmStr, err := client.StateVM(vmid)
	if err != nil {
		log.Debug("State read failed", zap.String("instance", inst.GetUuid()), zap.Error(err))
		return
	}
	next := powerState(inst, state, lcm, stateStr, lcmStr)
	if next == nil || samePower(inst, next) {
		return
	}
	inst.State = next
	datas.StatePublisher(datas.POST_INST_STATE)(inst.GetUuid(), next)
}

func (l *spLane) editLoop() {
	log := l.logger().Named("EditLoop")
	log.Info("Edit loop started", zap.String("sp", l.sp))
	for {
		l.editPass(log)
		time.Sleep(editLoopGap)
	}
}

func (l *spLane) editPass(log *zap.Logger) {
	client := l.client()
	if client == nil || l.s == nil {
		return
	}
	for _, ig := range l.groups() {
		for _, inst := range ig.GetInstances() {
			if inst.GetStatus() == statuspb.NoCloudStatus_DEL || !ops.HasVMID(inst) {
				continue
			}
			// A VM the billing pass is on is left for the next retry. OpenNebula is
			// called only when a queue exists, and that call holds this VM.
			mu := l.vmMutex(inst.GetUuid())
			if !mu.TryLock() {
				continue
			}
			ops.EnsureFromSpec(inst)
			if len(ops.Parse(inst.GetData())) > 0 {
				l.s.settlePendingOps(log, client, ig, inst)
			}
			mu.Unlock()
		}
	}
}

func queuedInstances(ig *ipb.InstancesGroup) []*ipb.Instance {
	var out []*ipb.Instance
	for _, inst := range ig.GetInstances() {
		if inst.GetStatus() == statuspb.NoCloudStatus_DEL || !ops.HasVMID(inst) {
			continue
		}
		if len(ops.Parse(inst.GetData())) == 0 {
			continue
		}
		out = append(out, inst)
	}
	return out
}

// powerState reports on/off from OpenNebula and keeps the networking already
// stored on the instance. It does not read or write instance data.
func powerState(inst *ipb.Instance, oneState, oneLcm int, stateStr, lcmStr string) *stpb.State {
	meta := map[string]*structpb.Value{}
	if prev := inst.GetState().GetMeta(); prev != nil {
		for k, v := range prev {
			meta[k] = v
		}
	}
	meta["state"] = structpb.NewNumberValue(float64(oneState))
	meta["state_str"] = structpb.NewStringValue(stateStr)
	meta["lcm_state"] = structpb.NewNumberValue(float64(oneLcm))
	meta["lcm_state_str"] = structpb.NewStringValue(lcmStr)
	req := actions.MakePostStateRequest(inst.GetUuid(), meta)
	if req.GetState() == nil {
		return nil
	}
	req.State.Interfaces = inst.GetState().GetInterfaces()
	return req.State
}

func samePower(inst *ipb.Instance, next *stpb.State) bool {
	cur := inst.GetState()
	if cur.GetState() != next.GetState() {
		return false
	}
	return cur.GetMeta()["state"].GetNumberValue() == next.GetMeta()["state"].GetNumberValue() &&
		cur.GetMeta()["lcm_state"].GetNumberValue() == next.GetMeta()["lcm_state"].GetNumberValue()
}
