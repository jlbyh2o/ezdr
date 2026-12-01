# Design: Guests that leave a plan

> **Status:** Approved. Covers protected guests that are deleted (or moved
> away) on the primary, disks replaced under a protected VMID, and deleting
> the replicated data of guests that are no longer replicated. See
> [Cleanup](cleanup.md), [Replication](replication.md), and
> [DR plans](dr-plans.md).

## 1. Summary

- A plan protects guests by **VMID**, and its jobs replicate the disks the
  primary's latest inventory lists for those VMIDs. A guest that is deleted
  on the primary, or migrated to another node, **silently drops out of
  replication**. Today nothing alerts. The plan shows a validation error that
  blocks applying any change, and the **failover page refuses to fail over
  the whole plan**.
- New: such a guest is shown as **"Not on the primary"** in the plan, an
  **alert** fires, and it **no longer blocks** failover, tests, or applying
  changes. It is skipped instead. The administrator removes it from the
  plan, or it comes back.
- New: a **disk replaced under a protected VMID** (a new guest reusing the
  VMID, a restore from backup, a recreated disk) is detected from zrepl's
  "no common snapshot" error and explained. The administrator can **set the
  old replica aside** so replication starts over.
- New: the plan page lists **replicas no longer replicated**: from guests
  removed from the plan, guests deleted on the primary, removed disks, and
  replicas set aside. They can be **deleted** with a preview and a
  confirmation, like a deleted plan's data. On the primary, the plan's
  snapshots on a removed guest's disks are deleted too, if no plan
  replicates them any more.
- Nothing is deleted automatically, and Apply never deletes data: re-adding
  a guest before its data is deleted resumes incremental replication.

## 2. What happens today

| Event | Primary | DR host | Portal |
| --- | --- | --- | --- |
| Guest removed from the plan (Apply) | Its disks keep the plan's snapshots, zrepl's cursor bookmarks, and possibly a step hold, indefinitely: nothing prunes them | Its replicas stay with all their snapshots and the pull job's last-received hold, indefinitely: zrepl prunes only the datasets a job replicates | Nothing shown |
| Guest deleted on the primary | Proxmox destroys the disks with their snapshots (`zfs destroy -r`). This normally succeeds; it may fail while a transfer of that disk is running, and succeeds when retried. | As above: the replicas stay, frozen at the last replicated snapshot | Validation error "guest N no longer exists" (blocks Apply); the overview still lists it as "guest N", like a guest that's fine; RPO and health ignore it; **no alert**; the failover page shows the problem and **disables Start failover for the whole plan** |
| Guest migrated to another node | Unchanged on the other node; no longer replicated | As above | As for a deleted guest |
| New guest created with the same VMID | Its disks are added to replication automatically (the plan protects the VMID) | The pull fails for each disk whose replica exists: no common snapshot. The old replica stays as it was. | "Replication failing" and later "RPO exceeded" alerts with zrepl's error. The guest's configuration on the DR host is the new guest's, while its disks' replicas are the old guest's. |

An unplanned failover uses the last inventory the primary reported, so a
primary that is down still counts all its guests as present. A guest is
"not on the primary" only when the primary reported an inventory without it.

## 3. Guests not on the primary

### 3.1 Detection and display

- A plan guest whose VMID is missing from the primary's latest inventory is
  **not on the primary**. EZDR can't tell a deletion from a migration to
  another node, so the message names both: "Not on pve-1 any more (deleted
  or migrated)".
- The plan page lists the guest with that status and a **Remove from
  plan** action (an edit: Apply as usual). The overview lists it under its
  plan, greyed out, without a replication line.
- The plan isn't edited automatically: if the guest comes back (migrated
  back, or restored with its old disks), replication resumes.

### 3.2 Validation

"Guest N no longer exists" becomes a **warning**. It no longer blocks
activating, resuming, or applying unrelated changes. The plan can't
replicate the guest either way, and blocking other changes doesn't help.

### 3.3 Alert

A new alert, **"Protected guest missing"**, fires per plan when one of its
guests has been missing from the primary's inventory for 5 minutes. Hosts
report their inventory when it changes, so the portal times the absence
rather than counting reports. It names the guests. It resolves when they come
back or are removed from the plan. Reminders follow the usual 12 hours.

### 3.4 Failover and tests

- The failover and test pages list the guest as **"Skipped: not on the
  primary"**. It doesn't set the page's blocking problem, so the rest of
  the plan can fail over.
- Failover doesn't recover it, and its DNS records aren't switched: it may
  still serve from another node. Its replica stays on the DR host (section
  5), so it can still be recovered by hand.
- The DR host's recovery plan leaves it out too, so a break-glass failover
  skips it.
- A failback leaves alone the guests the failover skipped, even if they're
  back on the primary by then: nothing is copied over them.

## 4. Replaced disks

### 4.1 Detection

zrepl reports `no common snapshot or suitable bookmark between sender and
receiver` for a dataset when its replica exists but shares no snapshot with
the primary's disk. EZDR already collects per-dataset errors. When a
protected disk's dataset has this error, the plan shows it as **"Replaced
on the primary"**: "The disk on pve-1 has no snapshot in common with its
replica, so it was recreated (a new guest with this VMID, a restore from
backup, or a new disk). The replica still holds the old disk's data."

The existing "Replication failing" alert carries the same explanation
instead of zrepl's raw error.

### 4.2 Setting the old replica aside

The disk's row offers **Set the old replica aside**, with a confirmation:

- The DR host renames the replica to
  `<replica>-replaced-<YYYYMMDD-HHMMSS>` under the same parent. Holds and
  snapshots move with it; renaming doesn't need to release anything.
- The next pull replicates the disk in full to the original path.
- The set-aside replica appears in the list of replicas no longer
  replicated (section 5) and can be deleted from there.

Setting aside, rather than deleting, keeps the old data. The replaced disk
may be older than its replica: for example, after a restore from a backup
taken before the last replication.

Refused if the replica has clones (a test copy), or a storage or guest on
the DR host uses it. Also refused while the plan is failing over, failed
over, or failing back.

## 5. Replicas no longer replicated

### 5.1 Finding them

From the DR host's inventory, the portal lists the plan's **leftover
replicas**. These are datasets that:

- are under one of the plan's receive datasets;
- are named like a guest disk (`vm-N-disk-M`, `subvol-N-disk-M`, or
  either with a `-replaced-…` suffix);
- aren't one of the plan's current replica paths;
- aren't claimed by another plan's replica paths (equal, or nested either
  way: the check `PlanData` already does).

The preview (5.3) then confirms ownership on the DR host. A dataset counts
as the plan's only if its snapshots carry a last-received hold of one of
the plan's pull jobs (`zrepl_last_received_J_ezdr_<plan>_…_pull`), or it
has no zrepl holds at all and no other plan uses its receive dataset.
Anything else is listed as "not this plan's; remove by hand".

Ownership by hold, rather than by a stored list of former guests, also
finds data left before this feature, and survives a portal restore. A
receive dataset counts as shared when any other plan with the same DR host
maps to it, whether or not that plan's primary has reported an inventory.
A plan that was never activated has no leftovers: nothing under its
receive datasets is its own.

### 5.2 Display

The plan page shows a **"Data no longer replicated"** card when the list
isn't empty: each replica with its VMID, its size on the DR host
(`used_bytes`), and why it's there. The reason is one of:

- removed from the plan;
- not on the primary;
- disk removed;
- set aside.

A total shows what deleting all of them would free. The card has
**Delete…**.

### 5.3 Deleting

The dialog loads a preview from both hosts and lets the administrator pick
which replicas to delete (all selected by default).

| Host | Removed | Kept |
| --- | --- | --- |
| DR host | The selected replicas with their snapshots, after releasing this plan's holds on them; placeholder parents left empty | Everything else under the receive datasets |
| Primary | For each selected replica whose source disk still exists, **no plan replicates, and no zrepl job covers**: snapshots with the plan's prefix, this plan's zrepl cursor bookmarks and step holds on that disk | The disk itself; disks a plan replicates (all plans share the `ezdr_` prefix by default, so deleting by prefix would break their replication); disks a zrepl job on the primary covers, EZDR's or not (an adopted plan's prefix may be a hand-written job's) |

Safety checks are those of [Cleanup](cleanup.md) section 2.2: clones, use
by a storage or guest, foreign holds, and another plan's claim. They are
checked in the preview and again on each host before deleting. In addition:

- A replica that is one of the plan's current replica paths is refused.
  The portal checks against the plan's applied specification and the
  primary's latest inventory when the step runs, not when the preview
  loaded.
- Deleting is refused while the plan is failing over, failed over, failing
  back, or has a takeover running. A running test holds clones, which the
  clone check already refuses.
- Each host with something to delete must be online when the preview
  loads and when its step runs. A step on an offline host fails, and can
  be retried once the host is back.
- Confirmation: type the plan's name.

It runs as a runner with persisted, repeatable steps, as for deleting a
plan's data: **Delete on the primary**, then **Delete replicas on the DR
host**. The audit log records what each host removed.

### 5.4 Releasing holds per dataset

Deleting a plan's data uses `zrepl zfs-abstraction release-all --job`,
which releases a job's holds on every dataset. Here the plan's jobs keep
running for its other guests, so holds are released **per dataset**:

- The cleanup action gains a per-target list of job names whose holds and
  cursors may be removed (`DataTarget.release_jobs`).
- For destroy targets, the client runs `zfs release <tag> <snapshot>` for
  each hold whose tag ends in `_J_<job>`, then `zfs destroy -r`.
- For snapshot targets, it also destroys bookmarks named
  `zrepl_CURSOR_…_J_<job>` on that dataset.
- Holds from any other job or tool still refuse the target (as today).

This is safe while the jobs run because the dataset isn't in their
filesystems any more. zrepl only places and moves holds on datasets it
replicates. The portal checks that each host has acknowledged the desired
state without the dataset before it sends the step.

## 6. Changes by component

- **Client:** the per-target hold release (5.4) and the rename action
  (4.2). Both hosts need the new version; the portal checks the reported
  version and says which host needs updating.
- **Portal:** the missing-guest status, warning, and alert (section 3);
  failover and test option changes (3.4); "Replaced on the primary" from
  dataset errors (4.1); leftover replicas, preview, and runner (section 5).
- **Web UI:** the guest statuses on the plan page and overview, the "Data
  no longer replicated" card and dialog, and the Set aside action.
- No inventory or plan format changes.

## 7. Out of scope

- Recovering a guest that is not on the primary from its replica (an
  "undelete" failover of one guest).
- Leftover replicas of deleted plans (cleanup.md section 5 still applies).
- Deleting data automatically, on Apply or after a delay.
- Following a guest migrated to another node of the same cluster. The
  primary is one node: protecting the guest on its new node means adding
  that node as a primary of another plan.
