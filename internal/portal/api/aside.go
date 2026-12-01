package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"connectrpc.com/connect"

	clientv1 "github.com/jlbyh2o/ezdr/internal/gen/ezdr/client/v1"
	portalv1 "github.com/jlbyh2o/ezdr/internal/gen/ezdr/portal/v1"
	"github.com/jlbyh2o/ezdr/internal/plan"
	"github.com/jlbyh2o/ezdr/internal/portal/store"
)

// asideNow is the clock for set-aside names; tests replace it.
var asideNow = time.Now

// SetReplicaAside renames the replica of a disk replaced on the primary,
// so the next pull replicates the disk in full. The old replica keeps its
// data and appears among the plan's replicas no longer replicated. See
// docs/design/removed-guests.md, section 4.2.
func (s PlanService) SetReplicaAside(ctx context.Context, req *connect.Request[portalv1.SetReplicaAsideRequest]) (*connect.Response[portalv1.SetReplicaAsideResponse], error) {
	sp, _, err := s.loadPlan(ctx, req.Msg.PlanId)
	if err != nil {
		return nil, err
	}
	if sp.State != store.PlanActive || sp.AppliedSpec == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("only an active plan's replicas can be set aside"))
	}
	for _, busy := range []func(context.Context, string) (bool, error){s.takeoverRunning, s.failoverRunning, s.failbackRunning} {
		if running, err := busy(ctx, sp.ID); err != nil {
			return nil, internalError(err)
		} else if running {
			return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("the plan has a takeover, failover, or failback running"))
		}
	}
	spec, err := decodeSpec(sp.AppliedSpec)
	if err != nil {
		return nil, internalError(err)
	}
	primary, _, err := s.loadInventoriesFor(ctx, spec)
	if err != nil {
		return nil, internalError(err)
	}
	replica := ""
	for _, g := range plan.JobGroups(spec, primary) {
		for _, ds := range g.Datasets {
			if ds == req.Msg.Dataset {
				replica = g.ReceiveDataset + "/" + ds
			}
		}
	}
	if replica == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%s isn't one of the plan's replicated disks", req.Msg.Dataset))
	}
	// Only a replica the DR host reports in conflict with its disk.
	st, err := s.planHealth(ctx, sp)
	if err != nil {
		return nil, internalError(err)
	}
	replaced := false
	for _, d := range st.Datasets {
		if d.Dataset == req.Msg.Dataset && d.Replaced {
			replaced = true
		}
	}
	if !replaced {
		return nil, connect.NewError(connect.CodeFailedPrecondition,
			fmt.Errorf("%s's replica isn't in conflict with the disk on the primary", req.Msg.Dataset))
	}
	if !s.Hub.Online(spec.DrHostId) {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("the DR host isn't connected"))
	}

	newName := replica + "-replaced-" + asideNow().UTC().Format("20060102-150405")
	ack, err := s.request(ctx, spec.DrHostId, 2*time.Minute, &clientv1.Action{Kind: &clientv1.Action_ReplicaSetAside{
		ReplicaSetAside: &clientv1.ReplicaSetAside{Replica: replica, NewName: newName}}})
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("DR host: %w", err))
	}
	s.audit(ctx, currentUser(ctx).Username, "plan.replica_set_aside", "plan:"+sp.ID,
		fmt.Sprintf("plan %q: %s", sp.Name, strings.Join(ack.GetOutput(), "; ")))
	go func() {
		ctx := context.WithoutCancel(ctx)
		if err := s.wakePullJobs(ctx, sp.ID, spec); err != nil {
			slog.Warn("start replication after setting a replica aside", "plan", sp.Name, "err", err)
		}
	}()
	return connect.NewResponse(&portalv1.SetReplicaAsideResponse{NewName: newName}), nil
}
