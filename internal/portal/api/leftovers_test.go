package api

import (
	"context"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	inventoryv1 "github.com/jlbyh2o/ezdr/internal/gen/ezdr/inventory/v1"
	portalv1 "github.com/jlbyh2o/ezdr/internal/gen/ezdr/portal/v1"
	"github.com/jlbyh2o/ezdr/internal/portal/store"
)

// editStoredInventory changes a host's stored inventory.
func editStoredInventory(ctx context.Context, t *testing.T, d *Deps, hostID string, fn func(*inventoryv1.Inventory)) {
	t.Helper()
	stored, err := d.Store.HostInventory(ctx, hostID)
	if err != nil {
		t.Fatal(err)
	}
	inv := &inventoryv1.Inventory{}
	if err := proto.Unmarshal(stored.Data, inv); err != nil {
		t.Fatal(err)
	}
	fn(inv)
	data, _ := proto.Marshal(inv)
	if _, err := d.Store.PutInventory(ctx, store.Inventory{HostID: hostID, Data: data, Hash: []byte(time.Now().String()), CollectedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

func TestLeftoverDeletion(t *testing.T) {
	d, ctx, planID, primary, dr := failoverFixture(t)
	svc := PlanService{Deps: d}
	kind := portalv1.DataCleanupKind_DATA_CLEANUP_KIND_LEFTOVERS
	d.reconcile(ctx, "pve1", "dr1") // both hosts apply their configuration
	const r = "tank/ezdr/pve1/rpool/"
	editStoredInventory(ctx, t, d, "pve1", func(inv *inventoryv1.Inventory) {
		inv.ZfsDatasets = append(inv.ZfsDatasets, &inventoryv1.ZfsDataset{Name: "rpool/subvol-101-disk-0"},
			&inventoryv1.ZfsDataset{Name: "rpool/subvol-102-disk-0"})
	})
	editStoredInventory(ctx, t, d, "dr1", func(inv *inventoryv1.Inventory) {
		inv.ZfsDatasets = append(inv.ZfsDatasets,
			&inventoryv1.ZfsDataset{Name: r + "subvol-101-disk-0", UsedBytes: 1},                          // replicated
			&inventoryv1.ZfsDataset{Name: r + "subvol-101-disk-0-replaced-20261201-120000", UsedBytes: 2}, // set aside
			&inventoryv1.ZfsDataset{Name: r + "subvol-102-disk-0", UsedBytes: 4})                          // 102 isn't in the plan
	})

	list, err := svc.ListLeftoverReplicas(ctx, connect.NewRequest(&portalv1.ListLeftoverReplicasRequest{PlanId: planID}))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, l := range list.Msg.Replicas {
		got = append(got, strings.TrimPrefix(l.Dataset, r)+" "+strings.TrimPrefix(l.Reason.String(), "LEFTOVER_REASON_"))
	}
	if strings.Join(got, ", ") != "subvol-101-disk-0-replaced-20261201-120000 SET_ASIDE, subvol-102-disk-0 REMOVED_FROM_PLAN" {
		t.Fatalf("leftovers = %v", got)
	}

	// A draft that never replicated has no leftovers, whatever is under its
	// receive dataset.
	p0, _ := svc.GetPlan(ctx, connect.NewRequest(&portalv1.GetPlanRequest{Id: planID}))
	draftSpec := proto.CloneOf(p0.Msg.Plan.Spec)
	draftSpec.Name, draftSpec.Guests = "Draft", nil
	draft, err := svc.CreatePlan(ctx, connect.NewRequest(&portalv1.CreatePlanRequest{Spec: draftSpec}))
	if err != nil {
		t.Fatal(err)
	}
	if l, err := svc.ListLeftoverReplicas(ctx, connect.NewRequest(&portalv1.ListLeftoverReplicasRequest{PlanId: draft.Msg.Plan.Id})); err != nil || len(l.Msg.Replicas) != 0 {
		t.Errorf("draft leftovers = %v, %v", l, err)
	}

	all := []string{r + "subvol-101-disk-0-replaced-20261201-120000", r + "subvol-102-disk-0"}
	if _, err := svc.PreviewLeftoverDeletion(ctx, connect.NewRequest(&portalv1.PreviewLeftoverDeletionRequest{PlanId: planID,
		Datasets: []string{r + "subvol-101-disk-0"}})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("preview with a replicated replica: %v", err)
	}
	// The draft shares the receive dataset: only the plan's holds prove a
	// replica is its own.
	dr.mu.Lock()
	dr.noHolds = true
	dr.mu.Unlock()
	pre, err := svc.PreviewLeftoverDeletion(ctx, connect.NewRequest(&portalv1.PreviewLeftoverDeletionRequest{PlanId: planID, Datasets: all}))
	if err != nil || len(pre.Msg.Preview.Problems) != 2 || !strings.Contains(pre.Msg.Preview.Problems[0], "another plan also receives") {
		t.Fatalf("preview without holds = %v, %v", pre, err)
	}
	dr.mu.Lock()
	dr.noHolds = false
	dr.mu.Unlock()
	pre, err = svc.PreviewLeftoverDeletion(ctx, connect.NewRequest(&portalv1.PreviewLeftoverDeletionRequest{PlanId: planID, Datasets: all}))
	if err != nil {
		t.Fatal(err)
	}
	p := pre.Msg.Preview
	if len(p.Problems) != 0 || len(p.Hosts[0].Datasets) != 1 || p.Hosts[0].Datasets[0].Dataset != "rpool/subvol-102-disk-0" ||
		len(p.Hosts[1].Datasets) != 2 || len(p.Hosts[0].ReleaseJobs) != 0 || len(p.Hosts[1].Datasets[0].ReleaseJobs) == 0 {
		t.Fatalf("preview = %v", p)
	}

	start := func(name, fp string) error {
		_, err := svc.StartLeftoverDeletion(ctx, connect.NewRequest(&portalv1.StartLeftoverDeletionRequest{PlanId: planID, Datasets: all,
			ConfirmName: name, PreviewFingerprint: fp}))
		return err
	}
	if err := start("main", p.Fingerprint); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("wrong confirmation: %v", err)
	}
	if err := start("Main", "stale"); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("stale preview: %v", err)
	}
	if err := start("Main", p.Fingerprint); err != nil {
		t.Fatal(err)
	}
	c := waitCleanup(ctx, t, d, kind, planID, portalv1.DataCleanupState_DATA_CLEANUP_STATE_COMPLETED)
	if c.Steps[0].Status != "done" || c.Steps[1].Status != "done" {
		t.Errorf("steps = %v", c.Steps)
	}
	// No whole job is released: the plan keeps replicating guest 101.
	if got := primary.did(); got[len(got)-1] != "cleanup rpool/subvol-102-disk-0:ezdr_ release " {
		t.Errorf("primary actions = %q", got)
	}
	if got := dr.did(); got[len(got)-1] != "cleanup "+all[0]+":destroy,"+all[1]+":destroy release " {
		t.Errorf("DR actions = %q", got)
	}
	if sp, _ := d.Store.PlanByID(ctx, planID); sp.State != store.PlanActive {
		t.Errorf("plan state = %s", sp.State)
	}

	// Before each step, what's deleted must still not be replicated.
	err = d.checkLeftoverStep(ctx, &portalv1.HostDataCleanup{HostId: "dr1", Hostname: "dr1", Role: "DR host",
		Datasets: []*portalv1.DatasetCleanup{{Dataset: r + "subvol-101-disk-0", Destroy: true}}})
	if err == nil || !strings.Contains(err.Error(), `replicated by plan "Main"`) {
		t.Errorf("check of a replicated replica: %v", err)
	}
	err = d.checkLeftoverStep(ctx, &portalv1.HostDataCleanup{HostId: "pve1", Hostname: "pve1", Role: "primary",
		Datasets: []*portalv1.DatasetCleanup{{Dataset: "rpool/subvol-101-disk-0", Prefix: "ezdr_"}}})
	if err == nil {
		t.Error("check of a replicated disk passed")
	}
}
