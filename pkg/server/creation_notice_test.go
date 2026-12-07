package server

import (
	"testing"

	ipb "github.com/slntopp/nocloud-proto/instances"
	stpb "github.com/slntopp/nocloud-proto/states"
	"google.golang.org/protobuf/types/known/structpb"
)

func instanceWithPublic(state stpb.NoCloudState, ips []any, notified bool) *ipb.Instance {
	inst := &ipb.Instance{
		State: &stpb.State{State: state},
		Data:  map[string]*structpb.Value{},
	}
	if notified {
		inst.Data["creation_notification"] = structpb.NewBoolValue(true)
	}
	if ips != nil {
		networking, err := structpb.NewStruct(map[string]any{"public": ips})
		if err != nil {
			panic(err)
		}
		inst.State.Meta = map[string]*structpb.Value{
			"networking": structpb.NewStructValue(networking),
		}
	}
	return inst
}

func TestInstanceReadyForCreationNotice(t *testing.T) {
	cases := []struct {
		name string
		inst *ipb.Instance
		want bool
	}{
		{"no state", &ipb.Instance{}, false},
		{"running without networking", instanceWithPublic(stpb.NoCloudState_RUNNING, nil, false), false},
		{"running with empty public list", instanceWithPublic(stpb.NoCloudState_RUNNING, []any{}, false), false},
		{"running with blank address", instanceWithPublic(stpb.NoCloudState_RUNNING, []any{"  "}, false), false},
		{"address while not running", instanceWithPublic(stpb.NoCloudState_PENDING, []any{"185.66.71.246"}, false), false},
		{"running with address", instanceWithPublic(stpb.NoCloudState_RUNNING, []any{"185.66.71.246"}, false), true},
		{"already notified", instanceWithPublic(stpb.NoCloudState_RUNNING, []any{"185.66.71.246"}, true), false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := instanceReadyForCreationNotice(tc.inst); got != tc.want {
				t.Fatalf("ready = %v, want %v", got, tc.want)
			}
		})
	}
}
