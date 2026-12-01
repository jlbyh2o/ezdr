package api

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"connectrpc.com/connect"

	planv1 "github.com/jlbyh2o/ezdr/internal/gen/ezdr/plan/v1"
	portalv1 "github.com/jlbyh2o/ezdr/internal/gen/ezdr/portal/v1"
	"github.com/jlbyh2o/ezdr/internal/plan"
	"github.com/jlbyh2o/ezdr/internal/portal/store"
	"github.com/jlbyh2o/ezdr/internal/replication"
)

// Replicas a plan no longer replicates: listing them, and deleting them
// with their disks' snapshots. See docs/design/removed-guests.md, section 5.

// leftoverInputs is what finding and deleting a plan's leftovers needs.
type leftoverInputs struct {
	spec        *planv1.PlanSpec // what the plan replicates
	primary, dr *plan.Host
	leftovers   []replication.Leftover
}

// replicatedSpec is what a plan replicates: its applied specification,
// unless it's a draft (which replicates nothing, and whose editing
// specification says which replicas are still its own).
func replicatedSpec(sp store.Plan) (*planv1.PlanSpec, error) {
	if sp.State != store.PlanDraft && sp.AppliedSpec != nil {
		return decodeSpec(sp.AppliedSpec)
	}
	return decodeSpec(sp.Spec)
}

func (s PlanService) leftoverInputs(ctx context.Context, sp store.Plan) (*leftoverInputs, error) {
	spec, err := replicatedSpec(sp)
	if err != nil {
		return nil, err
	}
	in := &leftoverInputs{spec: spec}
	// A plan that never replicated has no leftovers: what's under its
	// receive datasets isn't its own.
	if sp.AppliedSpec == nil {
		return in, nil
	}
	if in.primary, err = s.loadHost(ctx, spec.PrimaryHostId); err != nil {
		return nil, err
	}
	if in.dr, err = s.loadHost(ctx, spec.DrHostId); err != nil {
		return nil, err
	}
	if in.primary == nil || in.dr == nil || in.primary.Inventory == nil || in.dr.Inventory == nil {
		return in, nil
	}
	all, err := s.Store.ListPlans(ctx)
	if err != nil {
		return nil, err
	}
	others, err := s.otherReplicas(ctx, all, sp.ID, spec.DrHostId)
	if err != nil {
		return nil, err
	}
	// otherReplicas skips plans whose primary has no inventory: their
	// receive datasets still count as shared, from their specifications.
	for _, p := range all {
		if p.ID == sp.ID || p.DRHostID != spec.DrHostId {
			continue
		}
		o := plan.OtherReplicas{Plan: p.Name}
		for _, b := range [][]byte{p.Spec, p.AppliedSpec} {
			if b == nil {
				continue
			}
			other, err := decodeSpec(b)
			if err != nil {
				return nil, err
			}
			for _, m := range other.StorageMappings {
				o.ReceiveDatasets = append(o.ReceiveDatasets, m.ReceiveDataset)
			}
		}
		others = append(others, o)
	}
	in.leftovers = replication.Leftovers(spec, in.primary.Inventory, in.dr.Inventory, others)
	return in, nil
}

// ListLeftoverReplicas lists the plan's replicas it no longer replicates.
func (s PlanService) ListLeftoverReplicas(ctx context.Context, req *connect.Request[portalv1.ListLeftoverReplicasRequest]) (*connect.Response[portalv1.ListLeftoverReplicasResponse], error) {
	sp, _, err := s.loadPlan(ctx, req.Msg.PlanId)
	if err != nil {
		return nil, err
	}
	in, err := s.leftoverInputs(ctx, sp)
	if err != nil {
		return nil, internalError(err)
	}
	resp := &portalv1.ListLeftoverReplicasResponse{}
	for _, l := range in.leftovers {
		resp.Replicas = append(resp.Replicas, &portalv1.LeftoverReplica{Dataset: l.Dataset, Vmid: l.VMID, Reason: l.Reason,
			UsedBytes: l.UsedBytes, SourceDataset: l.Source})
	}
	return connect.NewResponse(resp), nil
}

// leftoverPreview previews deleting the chosen leftovers.
func (s PlanService) leftoverPreview(ctx context.Context, sp store.Plan, datasets []string) (*portalv1.DataCleanupPreview, error) {
	if err := s.refuseIfFailedOver(ctx, sp.ID); err != nil {
		return nil, err
	}
	if running, err := s.takeoverRunning(ctx, sp.ID); err != nil {
		return nil, internalError(err)
	} else if running {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("the plan's takeover is running"))
	}
	if active, err := s.deletionActive(ctx, sp.ID); err != nil {
		return nil, internalError(err)
	} else if active {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("the plan's data is being deleted"))
	}
	if len(datasets) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("choose the replicas to delete"))
	}
	in, err := s.leftoverInputs(ctx, sp)
	if err != nil {
		return nil, internalError(err)
	}
	if in.primary == nil || in.primary.Inventory == nil || in.dr == nil || in.dr.Inventory == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("both hosts must exist and have reported an inventory"))
	}
	var chosen []replication.Leftover
	for _, ds := range datasets {
		i := slices.IndexFunc(in.leftovers, func(l replication.Leftover) bool { return l.Dataset == ds })
		if i < 0 {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%s isn't a replica the plan no longer replicates", ds))
		}
		chosen = append(chosen, in.leftovers[i])
	}
	replicated, err := s.replicatedDatasets(ctx, in.spec.PrimaryHostId, true)
	if err != nil {
		return nil, internalError(err)
	}
	pri, drc := replication.LeftoverData(sp.ID, in.spec, in.primary.Inventory, chosen, func(ds string) string { return replicated[ds] })
	p, err := s.scanCleanup(ctx, in.spec, pri, drc)
	if err != nil {
		return nil, err
	}
	// Under a receive dataset another plan also uses, only the plan's own
	// holds prove a replica is its own.
	for _, ds := range p.GetHosts()[1].GetDatasets() {
		i := slices.IndexFunc(chosen, func(l replication.Leftover) bool { return l.Dataset == ds.Dataset })
		if i >= 0 && chosen[i].Shared && ds.HeldByJobs == 0 {
			const problem = "another plan also receives into its receive dataset, and it has none of this plan's holds: remove it by hand if it's this plan's"
			ds.Problems = append(ds.Problems, problem)
			p.Problems = append(p.Problems, fmt.Sprintf("%s: %s: %s", p.Hosts[1].Hostname, ds.Dataset, problem))
		}
	}
	p.Fingerprint = fingerprint(p)
	return p, nil
}

// PreviewLeftoverDeletion asks both hosts what deleting the chosen
// leftovers would remove.
func (s PlanService) PreviewLeftoverDeletion(ctx context.Context, req *connect.Request[portalv1.PreviewLeftoverDeletionRequest]) (*connect.Response[portalv1.PreviewLeftoverDeletionResponse], error) {
	sp, _, err := s.loadPlan(ctx, req.Msg.PlanId)
	if err != nil {
		return nil, err
	}
	p, err := s.leftoverPreview(ctx, sp, req.Msg.Datasets)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&portalv1.PreviewLeftoverDeletionResponse{Preview: p}), nil
}

// StartLeftoverDeletion deletes what the reviewed preview listed.
func (s PlanService) StartLeftoverDeletion(ctx context.Context, req *connect.Request[portalv1.StartLeftoverDeletionRequest]) (*connect.Response[portalv1.StartLeftoverDeletionResponse], error) {
	sp, _, err := s.loadPlan(ctx, req.Msg.PlanId)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Msg.ConfirmName) != sp.Name {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("type the plan's name to confirm"))
	}
	p, err := s.leftoverPreview(ctx, sp, req.Msg.Datasets)
	if err != nil {
		return nil, err
	}
	if err := checkFingerprint(p, req.Msg.PreviewFingerprint); err != nil {
		return nil, err
	}
	c, err := s.startCleanup(ctx, sp, portalv1.DataCleanupKind_DATA_CLEANUP_KIND_LEFTOVERS, p)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&portalv1.StartLeftoverDeletionResponse{Cleanup: c}), nil
}

// replicatedDatasets maps the datasets plans replicate now to the plans'
// names: as primary (the disks), or as DR host (the replica paths). Drafts
// replicate nothing.
func (d *Deps) replicatedDatasets(ctx context.Context, hostID string, asPrimary bool) (map[string]string, error) {
	all, err := d.Store.ListPlans(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	inventories := map[string]*plan.Host{}
	for _, p := range all {
		if p.State == store.PlanDraft || p.AppliedSpec == nil || (asPrimary && p.PrimaryHostID != hostID) || (!asPrimary && p.DRHostID != hostID) {
			continue
		}
		spec, err := decodeSpec(p.AppliedSpec)
		if err != nil {
			return nil, err
		}
		h, ok := inventories[p.PrimaryHostID]
		if !ok {
			if h, err = (PlanService{Deps: d}).loadHost(ctx, p.PrimaryHostID); err != nil {
				return nil, err
			}
			inventories[p.PrimaryHostID] = h
		}
		if h == nil || h.Inventory == nil {
			continue
		}
		for _, g := range plan.JobGroups(spec, h.Inventory) {
			for _, ds := range g.Datasets {
				if asPrimary {
					out[ds] = p.Name
				} else {
					out[g.ReceiveDataset+"/"+ds] = p.Name
				}
			}
		}
	}
	return out, nil
}

// checkLeftoverStep runs before each host's part of a leftover deletion:
// the host must have applied its current configuration, and no plan may
// replicate what's deleted now (a guest may have been added back since the
// preview).
func (d *Deps) checkLeftoverStep(ctx context.Context, h *portalv1.HostDataCleanup) error {
	if len(h.Datasets) == 0 {
		return nil
	}
	if !d.Hub.Online(h.HostId) {
		return fmt.Errorf("the %s (%s) is offline; retry once it's connected", h.Role, h.Hostname)
	}
	if err := d.awaitApplied(ctx, h.HostId); err != nil {
		return fmt.Errorf("%s: %w", h.Hostname, err)
	}
	replicated, err := d.replicatedDatasets(ctx, h.HostId, h.Role == "primary")
	if err != nil {
		return err
	}
	for _, ds := range h.Datasets {
		for r, name := range replicated {
			if r == ds.Dataset || strings.HasPrefix(r, ds.Dataset+"/") {
				return fmt.Errorf("%s is replicated by plan %q again; nothing was deleted on %s", ds.Dataset, name, h.Hostname)
			}
		}
	}
	return nil
}
