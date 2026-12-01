package api

import (
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	portalv1 "github.com/jlbyh2o/ezdr/internal/gen/ezdr/portal/v1"
)

func TestSetReplicaAside(t *testing.T) {
	d, ctx, planID, _, dr := failoverFixture(t)
	old := asideNow
	asideNow = func() time.Time { return time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC) }
	t.Cleanup(func() { asideNow = old })
	svc := PlanService{Deps: d}
	d.reconcile(ctx, "pve1", "dr1") // sends the DR host its pull jobs
	const disk = "rpool/subvol-101-disk-0"
	req := connect.NewRequest(&portalv1.SetReplicaAsideRequest{PlanId: planID, Dataset: disk})

	status := func() *portalv1.DatasetHealth {
		t.Helper()
		st, err := svc.GetPlanStatus(ctx, connect.NewRequest(&portalv1.GetPlanStatusRequest{Id: planID}))
		if err != nil || len(st.Msg.Datasets) != 1 {
			t.Fatalf("status = %v, %v", st, err)
		}
		return st.Msg.Datasets[0]
	}
	waitReport := func(conflict bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for status().Replaced != conflict {
			if time.Now().After(deadline) {
				t.Fatalf("replaced never became %v", conflict)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	// Without a conflict, nothing is set aside.
	waitReport(false)
	if _, err := svc.SetReplicaAside(ctx, req); err == nil || !strings.Contains(err.Error(), "isn't in conflict") {
		t.Fatalf("set aside without a conflict: %v", err)
	}

	dr.mu.Lock()
	dr.conflict = true
	dr.mu.Unlock()
	waitReport(true)
	if ds := status(); !strings.Contains(ds.Error, "so it was recreated") {
		t.Errorf("error = %q", ds.Error)
	}
	if _, err := svc.SetReplicaAside(ctx, connect.NewRequest(&portalv1.SetReplicaAsideRequest{PlanId: planID, Dataset: "rpool/other"})); err == nil {
		t.Error("set aside a disk the plan doesn't replicate")
	}
	res, err := svc.SetReplicaAside(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(res.Msg.NewName, "/"+disk+"-replaced-20261201-120000") {
		t.Errorf("new name = %s", res.Msg.NewName)
	}
	if got := strings.Join(dr.did(), "|"); !strings.Contains(got, "aside ") || !strings.Contains(got, res.Msg.NewName) {
		t.Errorf("DR actions = %s", got)
	}
	waitReport(false)
}
