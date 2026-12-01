package replication

import (
	"regexp"
	"slices"
	"strconv"
	"strings"

	clientv1 "github.com/jlbyh2o/ezdr/internal/gen/ezdr/client/v1"
	inventoryv1 "github.com/jlbyh2o/ezdr/internal/gen/ezdr/inventory/v1"
	planv1 "github.com/jlbyh2o/ezdr/internal/gen/ezdr/plan/v1"
	portalv1 "github.com/jlbyh2o/ezdr/internal/gen/ezdr/portal/v1"
	"github.com/jlbyh2o/ezdr/internal/plan"
)

// leftoverName matches a replica named like a guest disk, or one set aside
// after its disk was replaced: the disk's name, then the VMID, then the
// set-aside suffix, if any.
var leftoverName = regexp.MustCompile(`^((?:vm|subvol)-(\d+)-disk-\d+)(-replaced-\d{8}-\d{6})?$`)

// Leftover is a replica on the DR host that its plan no longer replicates.
// See docs/design/removed-guests.md, section 5.
type Leftover struct {
	// Dataset is the replica; Receive the receive dataset it's under.
	Dataset, Receive string
	// Source is the disk it was made from, on the primary.
	Source    string
	VMID      uint32
	Reason    portalv1.LeftoverReason
	UsedBytes uint64
	// Shared is set when another plan also receives into Receive, so only
	// the plan's holds on it prove that it's this plan's.
	Shared bool
}

// Leftovers lists a plan's replicas it no longer replicates: datasets
// named like guest disks under its receive datasets that aren't its current
// replica paths and that no other plan claims. spec is what the plan
// replicates (its applied specification, unless it's a draft).
func Leftovers(spec *planv1.PlanSpec, primary, dr *inventoryv1.Inventory, others []plan.OtherReplicas) []Leftover {
	current := map[string]bool{}
	for _, p := range plan.ReplicaPaths(spec, primary) {
		current[p] = true
	}
	inPlan := map[uint32]bool{}
	for _, g := range spec.GetGuests() {
		inPlan[g.Vmid] = true
	}
	onPrimary := map[uint32]bool{}
	for _, g := range primary.GetGuests() {
		onPrimary[g.Vmid] = true
	}
	var otherReceive []string
	for _, o := range others {
		otherReceive = append(otherReceive, o.ReceiveDatasets...)
	}
	var receive []string
	shared := map[string]bool{}
	for _, m := range spec.GetStorageMappings() {
		if m.ReceiveDataset != "" && !slices.Contains(receive, m.ReceiveDataset) {
			receive = append(receive, m.ReceiveDataset)
			// Shared also when nested either way: one plan's replicas are
			// then under the other's receive dataset.
			shared[m.ReceiveDataset] = slices.ContainsFunc(otherReceive, func(o string) bool {
				return o != "" && (within(o, m.ReceiveDataset) || within(m.ReceiveDataset, o))
			})
		}
	}

	var out []Leftover
	for _, d := range dr.GetZfsDatasets() {
		if current[d.Name] || claimed(d.Name, others) {
			continue
		}
		m := leftoverName.FindStringSubmatch(d.Name[strings.LastIndex(d.Name, "/")+1:])
		if m == nil {
			continue
		}
		for _, r := range receive {
			if !strings.HasPrefix(d.Name, r+"/") {
				continue
			}
			id, _ := strconv.ParseUint(m[2], 10, 32)
			l := Leftover{Dataset: d.Name, Receive: r, VMID: uint32(id), UsedBytes: d.UsedBytes, Shared: shared[r]}
			l.Source = strings.TrimSuffix(strings.TrimPrefix(d.Name, r+"/"), m[3])
			switch {
			case m[3] != "":
				l.Reason = portalv1.LeftoverReason_LEFTOVER_REASON_SET_ASIDE
			case !inPlan[l.VMID]:
				l.Reason = portalv1.LeftoverReason_LEFTOVER_REASON_REMOVED_FROM_PLAN
			case !onPrimary[l.VMID]:
				l.Reason = portalv1.LeftoverReason_LEFTOVER_REASON_NOT_ON_PRIMARY
			default:
				l.Reason = portalv1.LeftoverReason_LEFTOVER_REASON_DISK_REMOVED
			}
			out = append(out, l)
			break
		}
	}
	slices.SortFunc(out, func(a, b Leftover) int { return strings.Compare(a.Dataset, b.Dataset) })
	return out
}

// planJobs returns the names of the source jobs a plan may have run for the
// storages it maps to receive, with each kind of encryption. Holds and
// cursors are named after them.
func planJobs(planID string, spec *planv1.PlanSpec, receive string) []string {
	var jobs []string
	for _, m := range spec.GetStorageMappings() {
		if m.ReceiveDataset != receive {
			continue
		}
		for _, enc := range []bool{false, true} {
			jobs = append(jobs, JobName(planID, plan.JobGroup{SourceStorage: m.SourceStorage, Encrypted: enc}))
		}
	}
	slices.Sort(jobs)
	return slices.Compact(jobs)
}

// LeftoverData returns what deleting leftovers removes: on the DR host, the
// replicas, after releasing the plan's pull jobs' holds on them; on the
// primary, the plan's snapshots, holds, and cursors on each replica's
// disk, if it still exists, no plan replicates it (replicatedBy names the
// plan that does, or ""), and no zrepl job covers it. A set-aside replica's disk is the one now
// replicated, so it's never touched.
func LeftoverData(planID string, spec *planv1.PlanSpec, primary *inventoryv1.Inventory, leftovers []Leftover,
	replicatedBy func(dataset string) string) (pri, drc HostCleanup) {
	exists := map[string]bool{}
	for _, d := range primary.GetZfsDatasets() {
		exists[d.Name] = true
	}
	seen := map[string]bool{}
	for _, l := range leftovers {
		jobs := planJobs(planID, spec, l.Receive)
		pulls := make([]string, 0, len(jobs))
		for _, j := range jobs {
			pulls = append(pulls, PullJobName(j))
		}
		drc.Targets = append(drc.Targets, &clientv1.DataTarget{Dataset: l.Dataset, Destroy: true, EmptyParentsBelow: l.Receive, ReleaseJobs: pulls})

		if l.Reason == portalv1.LeftoverReason_LEFTOVER_REASON_SET_ASIDE || seen[l.Source] || !exists[l.Source] {
			continue
		}
		seen[l.Source] = true
		if other := replicatedBy(l.Source); other != "" {
			pri.Notes = append(pri.Notes, l.Source+" is replicated by plan "+strconv.Quote(other)+", so its snapshots stay")
			continue
		}
		// A zrepl job on the primary (another plan's, or not EZDR's) still
		// covers it: its snapshots may share the plan's prefix. This plan's
		// own jobs don't count: the inventory may list them as they were
		// before the guest left, and its applied spec is what's replicated.
		if job := coveringJob(primary, l.Source, JobName(planID, plan.JobGroup{})); job != "" {
			pri.Notes = append(pri.Notes, l.Source+" is covered by zrepl job "+job+", so its snapshots stay")
			continue
		}
		pri.Targets = append(pri.Targets, &clientv1.DataTarget{Dataset: l.Source, Prefix: spec.SnapshotPrefix, ReleaseJobs: jobs})
	}
	return pri, drc
}
