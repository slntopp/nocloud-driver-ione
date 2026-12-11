/*
Copyright © 2021-2022 Nikita Ivanovski info@slnt-opp.xyz

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/
package actions

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/slntopp/nocloud-driver-ione/pkg/utils"
	sppb "github.com/slntopp/nocloud-proto/services_providers"
	"io"
	"math"
	"net"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/slntopp/nocloud-proto/ansible"

	"github.com/slntopp/nocloud-driver-ione/pkg/datas"

	one "github.com/slntopp/nocloud-driver-ione/pkg/driver"
	billingpb "github.com/slntopp/nocloud-proto/billing"
	ipb "github.com/slntopp/nocloud-proto/instances"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"

	opennebulavm "github.com/OpenNebula/one/src/oca/go/src/goca/schemas/vm"
)

type ServiceAction func(
	one.IClient,
	*ipb.Instance,
	map[string]*structpb.Value,
) (*ipb.InvokeResponse, error)

type AnsibleAction func(
	context.Context,
	ansible.AnsibleServiceClient,
	map[string]any,
	*ipb.Instance,
	map[string]*structpb.Value,
	*sppb.ServicesProvider,
) (*ipb.InvokeResponse, error)

var Actions = map[string]ServiceAction{
	"poweroff":        Poweroff,
	"suspend":         Suspend,
	"reboot":          Reboot,
	"resume":          Resume,
	"reinstall":       Reinstall,
	"monitoring":      Monitoring,
	"state":           State,
	"snapcreate":      SnapCreate,
	"snapdelete":      SnapDelete,
	"snaprevert":      SnapRevert,
	"start_vnc":       StartVNC,
	"get_backup_info": GetBackupInfo,
	"freeze":          Freeze,
	"unfreeze":        Unfreeze,
}

var BillingActions = map[string]ServiceAction{
	"manual_renew": nil,
	"cancel_renew": CancelRenew,
	"free_renew":   FreeRenew,
}

var AnsibleActions = map[string]AnsibleAction{
	"exec":              BackupInstance,
	"check_linux_stats": CheckLinuxStats,
}

var AdminActions = map[string]bool{
	"suspend":         true,
	"get_backup_info": true,
}

// Creates new snapshot of vm
func SnapCreate(
	client one.IClient,
	inst *ipb.Instance,
	data map[string]*structpb.Value,
) (*ipb.InvokeResponse, error) {

	vmid, err := one.GetVMIDFromData(client, inst)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "VM ID is not present or can't be gathered by name")
	}

	snapName := ""
	if v, ok := data["snap_name"]; ok {
		snapName = v.GetStringValue()
	}

	err = client.SnapCreate(snapName, vmid)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Can't Create Snapshot, error: %v", err)
	}

	return StatusesClient(client, inst, data, &ipb.InvokeResponse{Result: true})
}

// Deletes Snapshot by ID
func SnapDelete(
	client one.IClient,
	inst *ipb.Instance,
	data map[string]*structpb.Value,
) (*ipb.InvokeResponse, error) {

	vmid, err := one.GetVMIDFromData(client, inst)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "VM ID is not present or can't be gathered by name")
	}

	snapID := -1
	if v, ok := data["snap_id"]; ok {
		snapID = int(v.GetNumberValue())
	} else {
		return nil, status.Errorf(codes.InvalidArgument, "No Snapshot id, error: %v", err)
	}

	err = client.SnapDelete(snapID, vmid)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Can't Delete Snapshot, error: %v", err)
	}

	return StatusesClient(client, inst, data, &ipb.InvokeResponse{Result: true})
}

// Reverts Snapshot by ID
func SnapRevert(
	client one.IClient,
	inst *ipb.Instance,
	data map[string]*structpb.Value,
) (*ipb.InvokeResponse, error) {

	vmid, err := one.GetVMIDFromData(client, inst)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "VM ID is not present or can't be gathered by name")
	}

	snapID := -1
	if v, ok := data["snap_id"]; ok {
		snapID = int(v.GetNumberValue())
	} else {
		return nil, status.Errorf(codes.InvalidArgument, "No Snapshot id, error: %v", err)
	}

	err = client.SnapRevert(snapID, vmid)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Can't Create Snapshot, error: %v", err)
	}

	return StatusesClient(client, inst, data, &ipb.InvokeResponse{Result: true})
}

func templateID(v *structpb.Value) int {
	if v == nil {
		return 0
	}
	if n := int(v.GetNumberValue()); n > 0 {
		return n
	}
	parsed, err := strconv.Atoi(v.GetStringValue())
	if err != nil || parsed <= 0 {
		return 0
	}
	return parsed
}

// Remove VM and create with same specs and user
func Reinstall(
	client one.IClient,
	inst *ipb.Instance,
	data map[string]*structpb.Value,
) (*ipb.InvokeResponse, error) {

	vmid, err := one.GetVMIDFromData(client, inst)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "VM ID is not present or can't be gathered by name")
	}

	var requested *structpb.Value
	if data != nil {
		requested = data["template_id"]
	}
	tid := templateID(requested)
	if tid == 0 {
		tid = templateID(inst.GetConfig()["template_id"])
	}
	if tid == 0 {
		return nil, status.Error(codes.InvalidArgument, "template_id is not saved on the instance")
	}
	autoStart := inst.GetConfig()["auto_start"].GetBoolValue()
	if inst.GetBillingPlan().GetMeta()["auto_start"].GetBoolValue() {
		autoStart = true
	}
	if !autoStart {
		return nil, status.Error(codes.FailedPrecondition, "auto_start is off, the driver will not create the VM")
	}
	err = client.ReinstallTemplate(
		vmid,
		tid,
		int(inst.GetResources()["drive_size"].GetNumberValue()),
	)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Can't Reinstall VM, error: %v", err)
	}
	if inst.Config == nil {
		inst.Config = map[string]*structpb.Value{}
	}
	inst.Config["template_id"] = structpb.NewNumberValue(float64(tid))
	if inst.Data == nil {
		inst.Data = map[string]*structpb.Value{}
	}
	delete(inst.Data, "vmid")
	if tmpl, tmplErr := client.GetTemplate(tid); tmplErr == nil {
		if pair, pairErr := tmpl.Template.GetPair("LOGO"); pairErr == nil {
			inst.Data["logo"] = structpb.NewStringValue(pair.Value)
		}
	}
	datas.DataPublisher(datas.POST_INST_DATA)(inst.GetUuid(), inst.GetData())

	return &ipb.InvokeResponse{Result: true}, nil
}

// Powers off a running VM
func Poweroff(
	client one.IClient,
	inst *ipb.Instance,
	data map[string]*structpb.Value,
) (*ipb.InvokeResponse, error) {

	vmid, err := one.GetVMIDFromData(client, inst)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "VM ID is not present or can't be gathered by name")
	}

	hard := false
	if v, ok := data["hard"]; ok {
		hard = v.GetBoolValue()
	}

	err = client.PoweroffVM(vmid, hard)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Can't Power Off VM, error: %v", err)
	}

	// return &ipb.InvokeResponse{Result: true}, nil
	return StatusesClient(client, inst, data, &ipb.InvokeResponse{Result: true})
}

// Saves a running VM
func Suspend(
	client one.IClient,
	inst *ipb.Instance,
	data map[string]*structpb.Value,
) (*ipb.InvokeResponse, error) {

	vmid, err := one.GetVMIDFromData(client, inst)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "VM ID is not present or can't be gathered by name")
	}

	err = client.SuspendVM(vmid)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Can't Suspend VM, error: %v", err)
	}

	// return &ipb.InvokeResponse{Result: true}, nil

	inst.Data["suspended_manually"] = structpb.NewBoolValue(true)

	go datas.DataPublisher(datas.POST_INST_DATA)(inst.GetUuid(), inst.GetData())
	return StatusesClient(client, inst, data, &ipb.InvokeResponse{Result: true})
}

// Reboots an already deployed VM
func Reboot(
	client one.IClient,
	inst *ipb.Instance,
	data map[string]*structpb.Value,
) (*ipb.InvokeResponse, error) {

	vmid, err := one.GetVMIDFromData(client, inst)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "VM ID is not present or can't be gathered by name")
	}

	hard := false
	if v, ok := data["hard"]; ok {
		hard = v.GetBoolValue()
	}

	err = client.RebootVM(vmid, hard)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Can't Reboot VM, error: %v", err)
	}

	// return &ipb.InvokeResponse{Result: true}, nil
	return StatusesClient(client, inst, data, &ipb.InvokeResponse{Result: true})
}

// Resumes the execution of a saved VM.
func Resume(
	client one.IClient,
	inst *ipb.Instance,
	data map[string]*structpb.Value,
) (*ipb.InvokeResponse, error) {

	vmid, err := one.GetVMIDFromData(client, inst)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "VM ID is not present or can't be gathered by name")
	}

	err = client.ResumeVM(vmid)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Can't Resume VM, error: %v", err)
	}

	if _, ok := data["date"]; ok {
		inst.Data["immune_date"] = data["date"]
	}

	inst.Data["suspended_manually"] = structpb.NewBoolValue(false)
	// Billing treats a powered-off VM with suspend_time as its own to resume;
	// left behind, it would undo the owner's next poweroff.
	delete(inst.Data, "suspend_time")

	go datas.DataPublisher(datas.POST_INST_DATA)(inst.GetUuid(), inst.GetData())
	// return &ipb.InvokeResponse{Result: true}, nil
	return StatusesClient(client, inst, data, &ipb.InvokeResponse{Result: true})
}

func Freeze(
	client one.IClient,
	inst *ipb.Instance,
	data map[string]*structpb.Value,
) (*ipb.InvokeResponse, error) {
	inst.Data["freeze"] = structpb.NewBoolValue(true)

	go datas.DataPublisher(datas.POST_INST_DATA)(inst.GetUuid(), inst.GetData())
	return StatusesClient(client, inst, data, &ipb.InvokeResponse{Result: true})
}

func Unfreeze(
	client one.IClient,
	inst *ipb.Instance,
	data map[string]*structpb.Value,
) (*ipb.InvokeResponse, error) {
	inst.Data["freeze"] = structpb.NewBoolValue(false)

	go datas.DataPublisher(datas.POST_INST_DATA)(inst.GetUuid(), inst.GetData())
	return StatusesClient(client, inst, data, &ipb.InvokeResponse{Result: true})
}

// Returns the VM state of the VirtualMachine
func State(
	client one.IClient,
	inst *ipb.Instance,
	data map[string]*structpb.Value,
) (*ipb.InvokeResponse, error) {

	vmid, err := one.GetVMIDFromData(client, inst)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "VM ID is not present or can't be gathered by name")
	}

	state, state_str, lcm_state, lcm_state_str, err := client.StateVM(vmid)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Can't get State VM, error: %v", err)
	}

	m := map[string]interface{}{
		"uuid":          inst.Uuid,
		"state":         state,
		"state_str":     state_str,
		"lcm_state":     lcm_state,
		"lcm_state_str": lcm_state_str,
		"ts":            time.Now().Unix(),
	}

	if inst.State != nil && inst.State.Meta != nil {
		if upd, ok := inst.State.Meta["updated"]; ok {
			m["updated"] = upd.GetListValue().AsSlice()
		}
	}

	m["networking"], err = client.NetworkingVM(vmid)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Can't get Networking VM, error: %v", err)
	}

	m["snapshots"], err = client.GetInstSnapshots(inst)
	if err != nil {
		return nil, err
	}
	meta, err := structpb.NewValue(m)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Can't pass State VM, error: %v", err)
	}

	return &ipb.InvokeResponse{Result: true, Meta: meta.GetStructValue().Fields}, nil
}

func StartVNC(
	client one.IClient,
	inst *ipb.Instance,
	data map[string]*structpb.Value,
) (*ipb.InvokeResponse, error) {

	log := client.Logger("StartVNC")

	secrets := client.GetSecrets()
	host := secrets["host"].GetStringValue()
	user := secrets["user"].GetStringValue()
	pass := secrets["pass"].GetStringValue()

	log.Debug("Creds", zap.Any("host", host), zap.Any("user", user), zap.Any("pass", pass))

	kind := "vnc"
	if _, ok := data["kind"]; ok {
		kind = data["kind"].GetStringValue()
	}

	log.Debug("Console", zap.Any("type", kind))

	vmid, err := one.GetVMIDFromData(client, inst)
	if err != nil {
		log.Debug("Error finding VM ID", zap.Error(err))
		return nil, status.Error(codes.InvalidArgument, "VM ID is not present or can't be gathered by name")
	}

	url := fmt.Sprintf("%s/vnc?kind=%s&vmid=%d", host, kind, vmid)

	log.Debug("Url", zap.String("Url", url))

	hc := &http.Client{}
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		log.Warn("Cannot build request", zap.Error(err))
		return nil, status.Error(codes.Internal, "Cannot build request")
	}
	req.SetBasicAuth(user, pass)

	res, err := hc.Do(req)
	if err != nil {
		log.Warn("Error performing request", zap.Error(err))
		return nil, status.Error(codes.Internal, "Error performing Request")
	}
	defer res.Body.Close()

	body, err := io.ReadAll(res.Body)
	if err != nil {
		log.Warn("Error reading response body", zap.Error(err))
		return nil, status.Error(codes.Internal, "Cannot read Body")
	}

	log.Debug("Body", zap.String("string", string(body)))

	var token_data map[string]interface{}
	err = json.Unmarshal(body, &token_data)
	if err != nil {
		log.Warn("Error Unmarshaling response", zap.ByteString("body", body), zap.Error(err))
		return nil, status.Error(codes.Internal, "Cannot Unmarshal Body")
	}

	res_struct, _ := structpb.NewStruct(token_data)
	return &ipb.InvokeResponse{
		Result: true, Meta: res_struct.GetFields(),
	}, nil
}

// Fetches data of the VM
func Monitoring(
	client one.IClient,
	inst *ipb.Instance,
	params map[string]*structpb.Value,
) (*ipb.InvokeResponse, error) {

	vmid, err := one.GetVMIDFromData(client, inst)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "VM ID is not present or can't be gathered by name")
	}

	m, err := client.Monitoring(vmid)
	if err != nil {
		log.Warn("Error getting monitoring data", zap.Int("vmid", vmid), zap.Error(err))
		return nil, status.Error(codes.Internal, "Cannot get monitoring data")
	}

	mon := map[string][]any{}
	if len(m.Records) != 0 {
		for _, el := range m.Records[0].Elements {
			if el.Key() != "TIMESTAMP" {
				mon[el.Key()] = []any{}
			}
		}
	}

	for _, record := range m.Records {
		pair, err := record.GetPair("TIMESTAMP")
		if err != nil {
			continue
		}
		timestamp := pair.Value

		for param := range mon {
			field, err := record.GetPair(param)
			if err != nil {
				continue
			}

			current := mon[field.Key()]
			mon[field.Key()] = append(current, []any{timestamp, field.Value})
		}
	}

	data := make(map[string]*structpb.Value)
	for param := range mon {
		log.Debug("Writing monitoring fields values", zap.String("field", param))
		value, err := structpb.NewValue(mon[param])
		if err != nil {
			log.Warn("Error while creating list value", zap.Error(err))
			continue
		}

		// Include all options if no params are provided
		if params == nil {
			data[param] = value
			continue
		}

		if _, ok := params[param]; ok {
			data[param] = value
		}
	}

	resp, err := StatusesClient(client, inst, data, &ipb.InvokeResponse{Result: true})
	if err != nil {
		return nil, err
	}

	// Merge meta and data
	for key, value := range data {
		if _, ok := resp.Meta[key]; !ok {
			resp.Meta[key] = value
		}
	}

	return resp, nil
}

func FreeRenew(
	client one.IClient,
	inst *ipb.Instance,
	data map[string]*structpb.Value,
) (*ipb.InvokeResponse, error) {
	instData := inst.GetData()
	instProduct := inst.GetProduct()
	billingPlan := inst.GetBillingPlan()

	kind := billingPlan.GetKind()
	if kind != billingpb.PlanKind_STATIC {
		return &ipb.InvokeResponse{Result: false}, status.Error(codes.Internal, "Not implemented for dynamic plan")
	}

	lastMonitoring, ok := instData["last_monitoring"]
	if !ok {
		return &ipb.InvokeResponse{Result: false}, status.Error(codes.Internal, "No last_monitoring data")
	}
	lastMonitoringValue := int64(lastMonitoring.GetNumberValue())

	period := billingPlan.GetProducts()[instProduct].GetPeriod()
	pkind := billingPlan.GetProducts()[instProduct].GetPeriodKind()

	end := lastMonitoringValue + period
	if pkind != billingpb.PeriodKind_DEFAULT {
		end = utils.AlignPaymentDate(lastMonitoringValue, end, period, inst)
	}

	instData["last_monitoring"] = structpb.NewNumberValue(float64(end))

	for _, resource := range billingPlan.GetResources() {
		period := resource.GetPeriod()
		key := fmt.Sprintf("%s_last_monitoring", resource.Key)
		lmValue, ok := instData[key]
		if _, has := inst.GetResources()[resource.Key]; !ok || period == 0 || !has {
			continue
		}
		lm := int64(lmValue.GetNumberValue())
		end := lm + period
		if resource.GetPeriodKind() != billingpb.PeriodKind_DEFAULT {
			end = utils.AlignPaymentDate(lm, end, period, inst)
		}
		instData[key] = structpb.NewNumberValue(float64(end))
	}

	for _, addonId := range inst.Addons {
		key := fmt.Sprintf("addon_%s_last_monitoring", addonId)
		lmValue, ok := instData[key]
		if ok {
			lm := int64(lmValue.GetNumberValue())
			end := lm + period
			if pkind != billingpb.PeriodKind_DEFAULT {
				end = utils.AlignPaymentDate(lm, end, period, inst)
			}
			instData[key] = structpb.NewNumberValue(float64(end))
		}
	}

	go utils.SendActualMonitoringData(instData, instData, inst.GetUuid(), datas.DataPublisher(datas.POST_INST_DATA))
	return &ipb.InvokeResponse{Result: true}, nil
}

func CancelRenew(
	client one.IClient,
	inst *ipb.Instance,
	data map[string]*structpb.Value,
) (*ipb.InvokeResponse, error) {
	instData := inst.GetData()
	instProduct := inst.GetProduct()
	billingPlan := inst.GetBillingPlan()

	kind := billingPlan.GetKind()
	if kind != billingpb.PlanKind_STATIC {
		return &ipb.InvokeResponse{Result: false}, status.Error(codes.Internal, "Not implemented for dynamic plan")
	}

	lastMonitoring, ok := instData["last_monitoring"]
	if !ok {
		return &ipb.InvokeResponse{Result: false}, status.Error(codes.Internal, "No last_monitoring data")
	}
	lastMonitoringValue := int64(lastMonitoring.GetNumberValue())

	period := billingPlan.GetProducts()[instProduct].GetPeriod()

	lastMonitoringValue = utils.AlignPaymentDate(lastMonitoringValue, lastMonitoringValue-period, period, inst)
	lastMonitoringValue = int64(math.Max(float64(lastMonitoringValue), float64(inst.Created)))
	instData["last_monitoring"] = structpb.NewNumberValue(float64(lastMonitoringValue))

	for _, resource := range billingPlan.GetResources() {
		period := resource.GetPeriod()
		key := fmt.Sprintf("%s_last_monitoring", resource.Key)
		lmValue, ok := instData[key]
		if _, has := inst.GetResources()[resource.Key]; !ok || period == 0 || !has {
			continue
		}
		lm := int64(lmValue.GetNumberValue())
		lm = utils.AlignPaymentDate(lm, lm-period, period, inst)
		lm = int64(math.Max(float64(lm), float64(inst.Created)))
		instData[key] = structpb.NewNumberValue(float64(lm))
	}

	for _, addonId := range inst.Addons {
		key := fmt.Sprintf("addon_%s_last_monitoring", addonId)
		lmValue, ok := instData[key]
		if ok {
			lm := int64(lmValue.GetNumberValue())
			lm = utils.AlignPaymentDate(lm, lm-period, period, inst)
			instData[key] = structpb.NewNumberValue(float64(lm))
		}
	}

	// cancel_renew intentionally rolls last_monitoring / *_last_monitoring back
	// by one period. Mark the payload authoritative so the core does not clamp
	// these date keys to their previous (higher) values.
	instData["_authoritative_dates"] = structpb.NewBoolValue(true)
	datas.DataPublisher(datas.POST_INST_DATA)(inst.GetUuid(), instData)
	return &ipb.InvokeResponse{Result: true}, nil
}

func GetBackupInfo(
	client one.IClient,
	inst *ipb.Instance,
	data map[string]*structpb.Value,
) (*ipb.InvokeResponse, error) {
	instData := inst.GetData()

	if instData == nil {
		return nil, status.Errorf(codes.InvalidArgument, "Instance data is nil")
	}

	vmid, ok := instData["vmid"]
	if !ok {
		return nil, status.Errorf(codes.InvalidArgument, "No vm id")
	}
	vmidVal := int(vmid.GetNumberValue())

	vm, err := client.GetVM(vmidVal)
	if err != nil {
		return nil, err
	}

	str, err := vm.MonitoringInfos.GetStr("DISK_0_ACTUAL_PATH")
	if err != nil {
		return nil, err
	}

	split := strings.Split(str, " ")
	if len(split) != 2 {
		return nil, status.Errorf(codes.InvalidArgument, "Failed to get info")
	}

	datastore := split[0][1 : len(split[0])-1]
	split = strings.Split(split[1], "/")

	if len(split) == 1 {
		return nil, status.Errorf(codes.InvalidArgument, "Failed to get dir")
	}
	dir := split[0]

	return &ipb.InvokeResponse{
		Result: true,
		Meta: map[string]*structpb.Value{
			"datastore": structpb.NewStringValue(datastore),
			"dir":       structpb.NewStringValue(dir),
		},
	}, nil
}

func BackupInstance(
	ctx context.Context,
	client ansible.AnsibleServiceClient,
	ansibleParams map[string]any,
	inst *ipb.Instance,
	data map[string]*structpb.Value,
	sp *sppb.ServicesProvider,
) (*ipb.InvokeResponse, error) {
	logger := log.Named("BackupInstance")

	oneClient, err := one.NewClientFromSP(sp, logger)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "Error making client: %v", err)
	}
	playbookUuid, ok := ansibleParams["playbook_uuid"].(string)
	if !ok {
		return nil, status.Errorf(codes.InvalidArgument, "No ansible playbook")
	}
	hop, ok := ansibleParams["hop"].(map[string]any)
	if !ok {
		return nil, status.Errorf(codes.InvalidArgument, "No ansible playbook")
	}

	// Set all params
	vm, err := oneClient.FindVMByInstance(inst)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, fmt.Sprintf("Failed to get vm by instance: %s", err.Error()))
	}
	monitoring, err := oneClient.Monitoring(vm.ID)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, fmt.Sprintf("Failed to do monitoring: %s", err.Error()))
	}
	var vmDir string
	for _, rec := range monitoring.Records {
		el, err := rec.GetPair("DISK_0_ACTUAL_PATH")
		if err == nil {
			vmDir = el.Value
		}
	}
	vmDir, datastoreKey := ExtractVMDirAndDatastore(vmDir)
	logger.Debug("Monitoring data", zap.String("vm_dir", vmDir), zap.String("datastore", datastoreKey))
	if vmDir == "" {
		return nil, status.Errorf(codes.InvalidArgument, fmt.Sprintf("Empty vmdir"))
	}
	snapshotDate := data["snapshot_date"].GetStringValue()

	datastores, ok := ansibleParams["datastores"].(map[string]any)
	if !ok {
		return nil, status.Errorf(codes.InvalidArgument, fmt.Sprintf("Failed to find datastores in service provider"))
	}
	datastore, ok := datastores[datastoreKey].(map[string]any)
	if !ok {
		return nil, status.Errorf(codes.InvalidArgument, fmt.Sprintf("Failed to find datastore by found datastore key: %s", datastoreKey))
	}
	datastoreHost, ok := datastore["ansible_host"].(string)
	if !ok || datastoreHost == "" {
		return nil, status.Errorf(codes.InvalidArgument, fmt.Sprintf("Failed to find datastore host: %s", datastoreKey))
	}
	var port *string
	datastorePort, ok := datastore["ansible_ssh_port"].(string)
	if ok && datastorePort != "" {
		port = &datastorePort
	}
	var python *string
	datastorePython, ok := datastore["ansible_python_interpreter"].(string)
	if ok && datastorePython != "" {
		python = &datastorePython
	}
	ansibleInstance := &ansible.Instance{
		Host:   datastoreHost,
		Port:   port,
		Python: python,
	}

	var (
		hopInstance      *ansible.Instance
		hopHost, hopPort string
		hopSshValue      *string
	)
	hopEnabled, _ := hop["enabled"].(bool)
	if hopEnabled {
		hopHost, ok = hop["host"].(string)
		if !ok {
			return nil, status.Errorf(codes.InvalidArgument, "No hop host")
		}
		hopPort, ok = hop["port"].(string)
		if !ok {
			return nil, status.Errorf(codes.InvalidArgument, "No hop port")
		}
		hopSsh, ok := hop["ssh"].(string)
		if !ok {
			return nil, status.Errorf(codes.InvalidArgument, "No hop ssh")
		}
		if hopSsh != "" {
			hopSshValue = &hopSsh
		}
		hopInstance = &ansible.Instance{
			Host: hopHost,
			Port: &hopPort,
		}
	}

	info := hop["info"]
	if info != nil && hopEnabled {
		infoVal, ok := info.(map[string]any)
		if !ok {
			return nil, status.Errorf(codes.InvalidArgument, "Failed to parse info")
		}

		hostInfo, ok := infoVal[datastoreHost].(map[string]any)
		if !ok {
			return nil, status.Errorf(codes.InvalidArgument, "Failed to host info")
		}
		ansibleHost, ok := hostInfo["ansible_host"].(string)
		if !ok {
			return nil, status.Errorf(codes.InvalidArgument, "Failed to get host")
		}
		python, ok := hostInfo["python"].(string)
		if !ok {
			return nil, status.Errorf(codes.InvalidArgument, "Failed to get python")
		}
		ansibleInstance.Python = &python
		ansibleInstance.AnsibleHost = &ansibleHost
	}

	run := &ansible.Run{
		SshKey: hopSshValue,
		Instances: []*ansible.Instance{
			ansibleInstance,
		},
		PlaybookUuid: playbookUuid,
		Vars: map[string]string{
			"vm_dir":        vmDir,
			"snapshot_date": snapshotDate,
		},
		Hop: hopInstance,
	}
	logger.Debug("Backup run", zap.Any("run", run))
	create, err := client.Create(ctx, &ansible.CreateRunRequest{
		Run: run,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create ansible run: %w", err)
	}
	inst.Data["running_playbook"] = structpb.NewStringValue(create.GetUuid())
	inst.Data["running_playbook_start"] = structpb.NewNumberValue(float64(time.Now().Unix()))
	datas.DataPublisher(datas.POST_INST_DATA)(inst.GetUuid(), inst.GetData())

	// Poweroff and wait for poweroff before start
	vmState, _, _, _, _ := oneClient.StateVM(vm.ID)
	if vmState != int(opennebulavm.Poweroff) {
		if err = oneClient.PoweroffVM(vm.ID, true); err != nil {
			inst.Data["running_playbook"] = structpb.NewStringValue("")
			inst.Data["running_playbook_start"] = structpb.NewNumberValue(0)
			datas.DataPublisher(datas.POST_INST_DATA)(inst.GetUuid(), inst.GetData())
			return nil, fmt.Errorf("failed to poweroff vm: %w", err)
		}
	}
	defer func() {
		if err = oneClient.ResumeVM(vm.ID); err != nil {
			logger.Error("Failed to resume vm", zap.Error(err))
		}
	}()
	logger.Debug("Waiting for vm poweroff", zap.Int("vm", vm.ID))
	oneClient.WaitForPoweroff(vm.ID)
	logger.Debug("Poweroff complete", zap.Int("vm", vm.ID))

	_, err = client.Exec(context.WithoutCancel(ctx), &ansible.ExecRunRequest{
		Uuid:       create.GetUuid(),
		WaitFinish: true,
	})
	if err != nil {
		inst.Data["running_playbook"] = structpb.NewStringValue("")
		inst.Data["running_playbook_start"] = structpb.NewNumberValue(0)
		datas.DataPublisher(datas.POST_INST_DATA)(inst.GetUuid(), inst.GetData())
		return nil, fmt.Errorf("failed to execute ansible run: %w", err)
	}

	return &ipb.InvokeResponse{
		Result: true,
	}, nil
}

func ExtractVMDirAndDatastore(s string) (string, string) {
	var datastore string
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "[") {
		if i := strings.IndexRune(s, ']'); i >= 0 {
			datastore = s[1:i]
			s = strings.TrimSpace(s[i+1:])
		}
	}
	s = strings.TrimSpace(s)
	s = strings.TrimRight(s, "/")
	if !strings.Contains(s, "/") {
		return "", datastore
	}
	dir := path.Dir(s)
	return strings.Trim(dir, "/"), datastore
}

func CheckLinuxStats(
	ctx context.Context,
	client ansible.AnsibleServiceClient,
	ansibleParams map[string]any,
	inst *ipb.Instance,
	data map[string]*structpb.Value,
	sp *sppb.ServicesProvider,
) (*ipb.InvokeResponse, error) {
	playbook, ok := ansibleParams["check_linux_playbook"].(string)
	if !ok {
		return nil, fmt.Errorf("no linux playbook in sp")
	}
	if inst == nil || inst.Config == nil {
		return nil, fmt.Errorf("no config data provided")
	}
	// Get hosts data (based on driver)
	var host, username, password string
	var port *string
	//
	username = inst.GetConfig()["username"].GetStringValue()
	password = inst.GetConfig()["password"].GetStringValue()
	host, port, _ = findInstanceHostPort(inst)
	if err := validateCredentials(host, username, password); err != nil {
		return nil, err
	}

	ansibleInstance := &ansible.Instance{
		Uuid: inst.GetUuid(),
		Host: host,
		Port: port,
		User: &username,
		Pass: &password,
	}
	if err := validateIP(host); err != nil {
		return &ipb.InvokeResponse{
			Result: false,
			Meta:   map[string]*structpb.Value{},
		}, fmt.Errorf("wrong ip")
	}
	if err := validatePort(port); err != nil {
		return &ipb.InvokeResponse{
			Result: false,
			Meta:   map[string]*structpb.Value{},
		}, fmt.Errorf("wrong port")
	}

	create, err := client.Create(ctx, &ansible.CreateRunRequest{
		Run: &ansible.Run{
			Instances: []*ansible.Instance{
				ansibleInstance,
			},
			PlaybookUuid: playbook,
			Vars:         map[string]string{},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create new runnable instance: %w", err)
	}
	_, err = client.Exec(ctx, &ansible.ExecRunRequest{
		Uuid:       create.GetUuid(),
		WaitFinish: true,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to execute: %w", err)
	}
	finished, err := client.Get(ctx, &ansible.GetRunRequest{Uuid: create.GetUuid()})
	if err != nil {
		return nil, fmt.Errorf("failed to get results: %w", err)
	}
	result := ""
	numbers := make([]int, 0)
	for num := range finished.Jobs {
		n, _ := strconv.Atoi(num)
		numbers = append(numbers, n)
	}
	slices.Sort(numbers)
	for _, num := range numbers {
		content := finished.Jobs[strconv.Itoa(num)]
		if strings.Contains(content, "Usage Stats") {
			result = content
		}
	}

	jsonRes := make(map[string]any)
	log.Debug("output", zap.String("ansible_result", result), zap.Any("in_json", jsonRes))
	if err = json.Unmarshal([]byte(result), &jsonRes); err != nil {
		return nil, fmt.Errorf("failed to get results: %w", err)
	}
	playbookOutput, ok := jsonRes["stdout"].(string)
	if !ok || playbookOutput == "" {
		return nil, fmt.Errorf("failed to get results. No results")
	}

	return &ipb.InvokeResponse{
		Result: true,
		Meta: map[string]*structpb.Value{
			"result": structpb.NewStringValue(playbookOutput),
		},
	}, nil
}

func findInstanceHostPort(inst *ipb.Instance) (string, *string, error) {
	var port *string
	if inst == nil {
		return "", port, fmt.Errorf("instance is nil")
	}
	if val, ok := inst.GetConfig()["host"]; ok && val.GetStringValue() != "" {
		if p, ok := inst.GetConfig()["port"]; ok && p.GetStringValue() != "" {
			pVal := p.GetStringValue()
			port = &pVal
		}
		return val.GetStringValue(), port, nil
	}
	for _, i := range inst.GetState().GetInterfaces() {
		if host, ok := i.GetData()["host"]; ok && host != "" {
			if p := i.GetData()["port"]; p != "" {
				port = &p
			}
			return host, port, nil
		}
	}
	return "", port, fmt.Errorf("not found")
}
func validateIP(ip string) error {
	parsedIP := net.ParseIP(ip)
	if parsedIP == nil {
		return fmt.Errorf("not valid IP address")
	}

	if parsedIP.To4() == nil && parsedIP.To16() == nil {
		return fmt.Errorf("ip address not an IPv4 address nor IPv6")
	}

	return nil
}
func validatePort(port *string) error {
	if port == nil {
		return nil
	}

	if _, err := strconv.Atoi(*port); err != nil {
		return fmt.Errorf("not a valid port. Must be a number")
	}

	return nil
}
func validateCredentials(host, password, username string) error {
	if host == "" {
		return fmt.Errorf("no host")
	}
	if username == "" {
		return fmt.Errorf("no username")
	}
	if password == "" {
		return fmt.Errorf("no password")
	}
	return nil
}
