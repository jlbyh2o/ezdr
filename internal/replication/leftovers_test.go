package replication

import (
	"fmt"
	"strings"
	"testing"

	inventoryv1 "github.com/jlbyh2o/ezdr/internal/gen/ezdr/inventory/v1"
	planv1 "github.com/jlbyh2o/ezdr/internal/gen/ezdr/plan/v1"
	portalv1 "github.com/jlbyh2o/ezdr/internal/gen/ezdr/portal/v1"
	"github.com/jlbyh2o/ezdr/internal/plan"
)

func TestLeftovers(t *testing.T) {
	disk := func(ds string) *inventoryv1.Disk {
		return &inventoryv1.Disk{Storage: "local-zfs", ZfsDataset: ds, Readiness: inventoryv1.Readiness_READINESS_REPLICABLE}
	}
	spec := &planv1.PlanSpec{SnapshotPrefix: "ezdr_", Guests: []*planv1.PlanGuest{{Vmid: 101}, {Vmid: 102}},
		StorageMappings: []*planv1.StorageMapping{{SourceStorage: "local-zfs", ReceiveDataset: "tank/ezdr/pve1"}}}
	primary := &inventoryv1.Inventory{
		Guests: []*inventoryv1.Guest{
			{Vmid: 101, Disks: []*inventoryv1.Disk{disk("rpool/data/vm-101-disk-0")}},
			{Vmid: 104, Disks: []*inventoryv1.Disk{disk("rpool/data/vm-104-disk-0")}},
			{Vmid: 105, Disks: []*inventoryv1.Disk{disk("rpool/data/vm-105-disk-0")}},
		},
		ZfsDatasets: []*inventoryv1.ZfsDataset{
			{Name: "rpool/data/vm-101-disk-0"}, {Name: "rpool/data/vm-104-disk-0"}, {Name: "rpool/data/vm-105-disk-0"},
		},
	}
	const r = "tank/ezdr/pve1/rpool/data/"
	dr := &inventoryv1.Inventory{ZfsDatasets: []*inventoryv1.ZfsDataset{
		{Name: "tank/ezdr/pve1"}, {Name: "tank/ezdr/pve1/rpool"}, {Name: "tank/ezdr/pve1/rpool/data"},
		{Name: r + "vm-101-disk-0", UsedBytes: 1},                          // replicated now
		{Name: r + "vm-101-disk-0-replaced-20261201-120000", UsedBytes: 2}, // set aside
		{Name: r + "vm-101-disk-1", UsedBytes: 3},                          // a disk 101 no longer has
		{Name: r + "vm-102-disk-0", UsedBytes: 4},                          // 102 isn't on the primary
		{Name: r + "vm-104-disk-0", UsedBytes: 5},                          // 104 was removed from the plan
		{Name: r + "vm-105-disk-0", UsedBytes: 6},                          // another plan's replica now
		{Name: "tank/elsewhere/rpool/data/vm-104-disk-0"},                  // not under the receive dataset
		{Name: r + "base-200-disk-0"},                                      // not a guest disk name
	}}
	others := []plan.OtherReplicas{{Plan: "Other", Paths: []string{r + "vm-105-disk-0"}, ReceiveDatasets: []string{"tank/ezdr/pve1"}}}

	got := Leftovers(spec, primary, dr, others)
	var lines []string
	for _, l := range got {
		lines = append(lines, fmt.Sprintf("%s %d %s %s %d shared=%v", strings.TrimPrefix(l.Dataset, r), l.VMID, l.Source,
			strings.TrimPrefix(l.Reason.String(), "LEFTOVER_REASON_"), l.UsedBytes, l.Shared))
	}
	want := []string{
		"vm-101-disk-0-replaced-20261201-120000 101 rpool/data/vm-101-disk-0 SET_ASIDE 2 shared=true",
		"vm-101-disk-1 101 rpool/data/vm-101-disk-1 DISK_REMOVED 3 shared=true",
		"vm-102-disk-0 102 rpool/data/vm-102-disk-0 NOT_ON_PRIMARY 4 shared=true",
		"vm-104-disk-0 104 rpool/data/vm-104-disk-0 REMOVED_FROM_PLAN 5 shared=true",
	}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Fatalf("leftovers:\n%s\nwant:\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}

	// Disk 104 still exists and no plan replicates it: its snapshots go.
	// Disk 101 is replicated (set aside), 101-disk-1 and 102 are gone.
	replicatedBy := func(ds string) string {
		if ds == "rpool/data/vm-101-disk-0" {
			return "Main"
		}
		return ""
	}
	pri, drc := LeftoverData("abcdefghij", spec, primary, got, replicatedBy)
	if g := targets(pri.Targets); g != "rpool/data/vm-104-disk-0:ezdr_" {
		t.Errorf("primary targets = %s", g)
	}
	if g := strings.Join(pri.Targets[0].ReleaseJobs, " "); g != "ezdr_abcdefgh_local-zfs ezdr_abcdefgh_local-zfs_enc" {
		t.Errorf("primary release jobs = %s", g)
	}
	if len(drc.Targets) != 4 || !drc.Targets[0].Destroy || drc.Targets[0].EmptyParentsBelow != "tank/ezdr/pve1" {
		t.Fatalf("DR targets = %v", drc.Targets)
	}
	if g := strings.Join(drc.Targets[3].ReleaseJobs, " "); g != "ezdr_abcdefgh_local-zfs_enc_pull ezdr_abcdefgh_local-zfs_pull" &&
		g != "ezdr_abcdefgh_local-zfs_pull ezdr_abcdefgh_local-zfs_enc_pull" {
		t.Errorf("DR release jobs = %s", g)
	}
	if len(pri.ReleaseJobs) != 0 || len(drc.ReleaseJobs) != 0 {
		t.Error("leftovers must not release whole jobs: they keep running for the plan's other guests")
	}

	// A disk a zrepl job still covers keeps its snapshots, with a note.
	covered := &inventoryv1.Inventory{ZfsDatasets: primary.ZfsDatasets, Zrepl: &inventoryv1.Zrepl{Jobs: []*inventoryv1.ZreplJob{
		{Name: "backup", Type: "push", Filesystems: []*inventoryv1.ZreplFilter{{Pattern: "rpool/data<", Include: true}}}}}}
	pri, _ = LeftoverData("abcdefghij", spec, covered, got, replicatedBy)
	if len(pri.Targets) != 0 || len(pri.Notes) != 1 || !strings.Contains(pri.Notes[0], "zrepl job backup") {
		t.Errorf("primary with a covering job = %v, notes %q", pri.Targets, pri.Notes)
	}

	// A disk another plan replicates keeps its snapshots, with a note.
	pri, _ = LeftoverData("abcdefghij", spec, primary, got, func(string) string { return "Other" })
	if len(pri.Targets) != 0 || len(pri.Notes) != 1 || !strings.Contains(pri.Notes[0], `plan "Other"`) {
		t.Errorf("primary with another plan = %v, notes %q", pri.Targets, pri.Notes)
	}
}

// Nested receive datasets count as shared: one plan's replicas are then
// under the other's receive dataset.
func TestLeftoversNestedReceiveShared(t *testing.T) {
	spec := &planv1.PlanSpec{StorageMappings: []*planv1.StorageMapping{{SourceStorage: "local-zfs", ReceiveDataset: "tank/dr"}}}
	dr := &inventoryv1.Inventory{ZfsDatasets: []*inventoryv1.ZfsDataset{{Name: "tank/dr/a/rpool/data/vm-300-disk-0"}}}
	for _, other := range []string{"tank/dr/a", "tank"} {
		got := Leftovers(spec, &inventoryv1.Inventory{}, dr, []plan.OtherReplicas{{Plan: "A", ReceiveDatasets: []string{other}}})
		if len(got) != 1 || !got[0].Shared {
			t.Errorf("other plan receiving into %s: leftovers = %+v", other, got)
		}
	}
	if got := Leftovers(spec, &inventoryv1.Inventory{}, dr, []plan.OtherReplicas{{Plan: "B", ReceiveDatasets: []string{"tank/drx"}}}); len(got) != 1 || got[0].Shared {
		t.Errorf("unrelated receive dataset: leftovers = %+v", got)
	}
}

// The plan's own jobs, as a stale inventory may still list them, don't
// keep a removed guest's disk from being cleaned up.
func TestLeftoverDataIgnoresOwnJobs(t *testing.T) {
	spec := &planv1.PlanSpec{SnapshotPrefix: "ezdr_",
		StorageMappings: []*planv1.StorageMapping{{SourceStorage: "local-zfs", ReceiveDataset: "tank/ezdr/pve1"}}}
	primary := &inventoryv1.Inventory{ZfsDatasets: []*inventoryv1.ZfsDataset{{Name: "rpool/data/vm-104-disk-0"}},
		Zrepl: &inventoryv1.Zrepl{Jobs: []*inventoryv1.ZreplJob{{Name: "ezdr_abcdefgh_local-zfs", Type: "source",
			Filesystems: []*inventoryv1.ZreplFilter{{Pattern: "rpool/data/vm-104-disk-0", Include: true}}}}}}
	leftovers := []Leftover{{Dataset: "tank/ezdr/pve1/rpool/data/vm-104-disk-0", Receive: "tank/ezdr/pve1",
		Source: "rpool/data/vm-104-disk-0", VMID: 104, Reason: portalv1.LeftoverReason_LEFTOVER_REASON_REMOVED_FROM_PLAN}}
	pri, _ := LeftoverData("abcdefghij", spec, primary, leftovers, func(string) string { return "" })
	if targets(pri.Targets) != "rpool/data/vm-104-disk-0:ezdr_" {
		t.Errorf("primary targets = %s, notes %q", targets(pri.Targets), pri.Notes)
	}
}
