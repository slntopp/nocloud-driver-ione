package server

import (
	"testing"

	"github.com/slntopp/nocloud-driver-ione/pkg/ops"
	ipb "github.com/slntopp/nocloud-proto/instances"
	stpb "github.com/slntopp/nocloud-proto/states"
	statuspb "github.com/slntopp/nocloud-proto/statuses"
	"google.golang.org/protobuf/types/known/structpb"
)

func TestPowerStateKeepsNetworkingAndData(t *testing.T) {
	inst := &ipb.Instance{
		Uuid: "518b70aa-8116-489c-b42b-df0e5f8fc005",
		Data: map[string]*structpb.Value{
			"vmid": structpb.NewNumberValue(6920),
		},
		State: &stpb.State{
			State: stpb.NoCloudState_RUNNING,
			Meta: map[string]*structpb.Value{
				"networking": structpb.NewStructValue(&structpb.Struct{Fields: map[string]*structpb.Value{
					"public": structpb.NewListValue(&structpb.ListValue{Values: []*structpb.Value{
						structpb.NewStringValue("185.66.71.244"),
					}}),
				}}),
			},
		},
	}

	next := powerState(inst, 8, 0, "POWEROFF", "LCM_INIT")
	if next.GetState() != stpb.NoCloudState_STOPPED {
		t.Fatalf("state %s", next.GetState())
	}
	got := next.GetMeta()["networking"].GetStructValue().GetFields()["public"].GetListValue().GetValues()
	if len(got) != 1 || got[0].GetStringValue() != "185.66.71.244" {
		t.Fatalf("networking lost: %v", next.GetMeta())
	}
	if inst.GetData()["vmid"].GetNumberValue() != 6920 {
		t.Fatal("power state wrote instance data")
	}
	if samePower(inst, next) {
		t.Fatal("poweroff must differ from the stored running state")
	}
}

func TestQueuedInstancesIgnoreIdleAndDeleted(t *testing.T) {
	idle := &ipb.Instance{Uuid: "idle", Data: map[string]*structpb.Value{"vmid": structpb.NewNumberValue(1)}}
	deleted := &ipb.Instance{
		Uuid:   "gone",
		Status: statuspb.NoCloudStatus_DEL,
		Data: map[string]*structpb.Value{
			"vmid":  structpb.NewNumberValue(2),
			ops.Key: structpb.NewListValue(&structpb.ListValue{Values: []*structpb.Value{structpb.NewStructValue(&structpb.Struct{Fields: map[string]*structpb.Value{"op": structpb.NewStringValue(ops.Disk), "status": structpb.NewStringValue("queued")}})}}),
		},
	}
	queued := &ipb.Instance{
		Uuid: "resize",
		Data: map[string]*structpb.Value{
			"vmid": structpb.NewNumberValue(3),
			ops.Key: structpb.NewListValue(&structpb.ListValue{Values: []*structpb.Value{
				structpb.NewStructValue(&structpb.Struct{Fields: map[string]*structpb.Value{
					"op":     structpb.NewStringValue(ops.Disk),
					"status": structpb.NewStringValue("queued"),
				}}),
			}}),
		},
	}
	got := queuedInstances(&ipb.InstancesGroup{Instances: []*ipb.Instance{idle, deleted, queued}})
	if len(got) != 1 || got[0].GetUuid() != "resize" {
		t.Fatalf("queue %v", got)
	}
}

func TestTryHoldSkipsVMWhileEditRuns(t *testing.T) {
	lane := &spLane{}
	inst := &ipb.Instance{
		Uuid: "vm",
		Data: map[string]*structpb.Value{"vmid": structpb.NewNumberValue(10)},
	}
	lane.vmMutex(inst.GetUuid()).Lock()
	if lane.tryHold(inst) != nil {
		t.Fatal("billing pass must leave a VM whose disk is being changed")
	}
	lane.vmMutex(inst.GetUuid()).Unlock()

	release := lane.tryHold(inst)
	if release == nil {
		t.Fatal("free VM must be monitored")
	}
	release()

	deleted := &ipb.Instance{Uuid: "vm", Status: statuspb.NoCloudStatus_DEL, Data: inst.Data}
	lane.vmMutex(deleted.GetUuid()).Lock()
	release = lane.tryHold(deleted)
	if release == nil {
		t.Fatal("deleted instance has no disk change to wait for")
	}
	release()
	lane.vmMutex(deleted.GetUuid()).Unlock()
}
