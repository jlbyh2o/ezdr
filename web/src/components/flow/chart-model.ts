import type { Edge, Node } from '@xyflow/react'

import { GuestType } from '@/gen/ezdr/inventory/v1/inventory_pb'
import {
  type GetOverviewResponse,
  HealthState,
  type OverviewGuest,
  type OverviewGuestReplication,
  type OverviewHost,
  type OverviewPlan,
  PlanState,
} from '@/gen/ezdr/portal/v1/portal_pb'
import { formatBytes, formatDuration } from '@/lib/format'
import { operationPath } from '@/lib/operations'
import { healthStates, type Tone } from '@/lib/status'

// The replication chart (docs/design/ui.md, section 3.1): primary hosts on
// the left, DR hosts on the right, each listing its guests by plan, with
// one edge per plan from the primary's section to the DR host's.

// A guest as shown in a host: running (green outline), standby (gray: a
// replica, or a stopped primary copy), pending (no replica yet), or
// unconfigured (in no plan, and not marked unprotected), or unprotected (the
// user chose not to protect it).
// missing: in a plan, but the primary's inventory doesn't list it (deleted
// or migrated).
export type GuestRole = 'running' | 'standby' | 'pending' | 'unconfigured' | 'unprotected' | 'test' | 'missing'

export type GuestCopy = {
  vmid: number
  name: string
  vm: boolean
  role: GuestRole
  locked: boolean
  status: string
  // Its disks: configured sizes, and the data they hold (ZFS disks only
  // when usedZfsOnly).
  allocated: bigint
  used: bigint
  usedZfsOnly: boolean
}

export type Section = { plan: OverviewPlan; guests: GuestCopy[] }

export type Side = 'primary' | 'dr' | 'none'

export type HostNodeData = {
  host: OverviewHost
  side: Side
  // Also plays the other role, in the other column.
  alsoOther: boolean
  sections: Section[]
  // Running test failovers' copies, by test.
  tests: TestGroup[]
  // Guests in no plan: still to decide, or not protected by choice.
  unconfigured: GuestCopy[]
  unprotected: GuestCopy[]
  // Where those guests are configured: a plan of this host (its Guests
  // section), or the host's page.
  configureAt: string
}

export type TestGroup = { planName: string; to: string; guests: GuestCopy[] }

export type HostNode = Node<HostNodeData, 'host'>
export type GuestEdgeData = {
  plan: OverviewPlan
  guest: GuestCopy
  replication?: OverviewGuestReplication
  primaryHostname: string
  drHostname: string
}
export type PlanEdge = Edge<GuestEdgeData, 'plan'>

// Sizes in pixels, shared with the host node's styles so the layout can
// compute each node's height.
export const size = {
  width: 320,
  columnGap: 280,
  rowGap: 24,
  header: 52,
  sectionHeader: 30,
  guest: 30,
  sectionGap: 8,
  padding: 10,
}

const failoverStates = [PlanState.FAILING_OVER, PlanState.FAILED_OVER, PlanState.FAILING_BACK]

function copy(g: OverviewGuest | undefined, vmid: number, role: GuestRole, fallbackName = ''): GuestCopy {
  return {
    vmid,
    name: g?.name || fallbackName || `guest ${vmid}`,
    vm: g ? g.type === GuestType.VM : true,
    role,
    locked: !!g?.lock,
    status: g?.status ?? '',
    allocated: g?.allocatedBytes ?? 0n,
    used: g?.usedBytes ?? 0n,
    usedZfsOnly: !!g?.usedZfsOnly,
  }
}

// storageDetails describes a guest's storage in short parts, such as "32
// GiB allocated". Usage comes with the hosts' periodic inventory, so it can
// be a few minutes old. replica is the space its replicas use on the DR
// host, when it's in a plan past the draft stage.
export function storageDetails(g: GuestCopy, replica?: bigint): string[] {
  if (g.allocated === 0n && g.used === 0n) return []
  const parts = [`${formatBytes(g.allocated)} allocated`]
  if (g.used > 0n) parts.push(`about ${formatBytes(g.used)} used${g.usedZfsOnly ? ' (ZFS disks only)' : ''}`)
  if (replica !== undefined) {
    parts.push(replica > 0n ? `about ${formatBytes(replica)} on the DR host` : 'not on the DR host yet')
  }
  return parts
}

// sectionAllocated is the total allocated size of a plan section's guests.
export function sectionAllocated(s: Section): bigint {
  return s.guests.reduce((sum, g) => sum + g.allocated, 0n)
}

function running(g?: OverviewGuest): boolean {
  return g?.status === 'running' && !g.lock
}

export function guestHandle(planId: string, vmid: number): string {
  return `${planId}:${vmid}`
}

// nodeHeight matches how HostNode renders its data.
export function nodeHeight(d: HostNodeData): number {
  let h = size.header + size.padding
  for (const s of d.sections) h += size.sectionHeader + Math.max(1, s.guests.length) * size.guest + size.sectionGap
  for (const list of [...d.tests.map((t) => t.guests), d.unconfigured, d.unprotected]) {
    if (list.length > 0) h += size.sectionHeader + list.length * size.guest + size.sectionGap
  }
  return h
}

// dimensions sizes a node before React Flow measures it. Each poll brings
// new node objects, and a node without a size is hidden until measured: the
// chart would blink, and the pulses along the edges jump, every poll.
function dimensions(d: HostNodeData) {
  return { width: size.width, initialHeight: nodeHeight(d) }
}

export function buildChart(ov: GetOverviewResponse): { nodes: HostNode[]; edges: PlanEdge[]; height: number } {
  const hosts = new Map(ov.hosts.map((h) => [h.id, h]))
  const byName = (a: { name: string }, b: { name: string }) => a.name.localeCompare(b.name)
  const plans = [...ov.plans].sort(byName)

  const primaryIds = [...new Set(plans.map((p) => p.primaryHostId))]
    .filter((id) => hosts.has(id))
    .sort((a, b) => hosts.get(a)!.hostname.localeCompare(hosts.get(b)!.hostname))
  // DR hosts in the order their primaries appear, to keep edges short.
  const drIds: string[] = []
  for (const pid of primaryIds) {
    for (const p of plans) {
      if (p.primaryHostId === pid && hosts.has(p.drHostId) && !drIds.includes(p.drHostId)) drIds.push(p.drHostId)
    }
  }

  // Guests in no plan, split by whether the user chose not to protect them.
  const loose = (host: OverviewHost, skip: (g: OverviewGuest) => boolean = () => false) => {
    const copies = host.guests.filter((g) => g.testPlanId)
    const tests: TestGroup[] = []
    for (const testId of new Set(copies.map((g) => g.testId))) {
      const mine = copies.filter((g) => g.testId === testId)
      const planId = mine[0].testPlanId
      tests.push({
        planName: plans.find((p) => p.id === planId)?.name ?? 'plan',
        to: operationPath.test(planId, testId),
        guests: mine.map((g) => copy(g, g.vmid, 'test')),
      })
    }
    const free = host.guests.filter((g) => !g.planId && !g.template && !g.testPlanId && !skip(g))
    const firstPlan = plans.find((p) => p.primaryHostId === host.id)
    return {
      tests,
      unconfigured: free.filter((g) => !g.excluded).map((g) => copy(g, g.vmid, 'unconfigured')),
      unprotected: free.filter((g) => g.excluded).map((g) => copy(g, g.vmid, 'unprotected')),
      configureAt: firstPlan ? `/plans/${firstPlan.id}#guests` : `/hosts/${host.id}`,
    }
  }

  const guestOf = (hostId: string, vmid: number) => hosts.get(hostId)?.guests.find((g) => g.vmid === vmid)
  // A plan guest is missing when its primary reported guests, but not it.
  const missing = (plan: OverviewPlan, vmid: number) =>
    (hosts.get(plan.primaryHostId)?.guests.length ?? 0) > 0 && !guestOf(plan.primaryHostId, vmid)

  const primaryNode = (id: string): HostNodeData => {
    const host = hosts.get(id)!
    const sections = plans
      .filter((p) => p.primaryHostId === id)
      .map((plan) => ({
        plan,
        guests: plan.vmids.map((vmid) => {
          const g = guestOf(id, vmid)
          return copy(g, vmid, missing(plan, vmid) ? 'missing' : running(g) ? 'running' : 'standby')
        }),
      }))
    return { host, side: 'primary', alsoOther: drIds.includes(id), sections, ...loose(host) }
  }

  const drNode = (id: string): HostNodeData => {
    const host = hosts.get(id)!
    const mine = plans
      .filter((p) => p.drHostId === id)
      .sort((a, b) => primaryIds.indexOf(a.primaryHostId) - primaryIds.indexOf(b.primaryHostId) || byName(a, b))
    const sections = mine.map((plan) => ({
      plan,
      guests: plan.vmids.map((vmid) => {
        const source = guestOf(plan.primaryHostId, vmid)
        const here = guestOf(id, vmid)
        let role: GuestRole = 'standby'
        if (plan.state === PlanState.DRAFT) role = 'pending'
        else if (failoverStates.includes(plan.state) && running(here)) role = 'running'
        else if (missing(plan, vmid)) role = 'missing'
        // Named after the primary's guest; locked only if the copy here is.
        return { ...copy(source, vmid, role, here?.name), locked: !!here?.lock }
      }),
    }))
    // Guests registered for failed-over plans are shown in their plan.
    const registered = new Set(mine.filter((p) => failoverStates.includes(p.state)).flatMap((p) => p.vmids))
    return { host, side: 'dr', alsoOther: primaryIds.includes(id), sections, ...loose(host, (g) => registered.has(g.vmid)) }
  }

  const left = primaryIds.map(primaryNode)
  const right = drIds.map(drNode)
  const column = (items: HostNodeData[]) => items.reduce((sum, d) => sum + nodeHeight(d) + size.rowGap, -size.rowGap)
  const leftHeight = Math.max(0, column(left))
  const rightHeight = Math.max(0, column(right))
  const top = Math.max(leftHeight, rightHeight)

  const nodes: HostNode[] = []
  const place = (items: HostNodeData[], x: number, height: number) => {
    let y = (top - height) / 2
    for (const d of items) {
      nodes.push({ id: `${d.side}:${d.host.id}`, type: 'host', position: { x, y }, data: d, ...dimensions(d) })
      y += nodeHeight(d) + size.rowGap
    }
  }
  place(left, 0, leftHeight)
  place(right, size.width + size.columnGap, rightHeight)

  // Hosts in no plan go in a row below.
  const used = new Set([...primaryIds, ...drIds])
  const others = ov.hosts
    .filter((h) => !used.has(h.id))
    .sort((a, b) => a.hostname.localeCompare(b.hostname))
    .map(
      (host): HostNodeData => ({
        host,
        side: 'none',
        alsoOther: false,
        sections: [],
        ...loose(host),
      }),
    )
  let height = top
  if (others.length > 0) {
    const y = top + (top > 0 ? size.rowGap * 2 : 0)
    let rowHeight = 0
    others.forEach((d, i) => {
      nodes.push({
        id: `none:${d.host.id}`,
        type: 'host',
        position: { x: i * (size.width + size.rowGap), y },
        data: d,
        ...dimensions(d),
      })
      rowHeight = Math.max(rowHeight, nodeHeight(d))
    })
    height = y + rowHeight
  }

  // One edge per guest, from its copy on the primary to its copy on the DR
  // host. Missing guests aren't replicated, so they have none.
  const edges: PlanEdge[] = plans
    .filter((p) => primaryIds.includes(p.primaryHostId) && drIds.includes(p.drHostId))
    .flatMap((plan) =>
      plan.vmids.filter((vmid) => !missing(plan, vmid)).map((vmid) => ({
        id: `guest:${plan.id}:${vmid}`,
        type: 'plan' as const,
        source: `primary:${plan.primaryHostId}`,
        sourceHandle: guestHandle(plan.id, vmid),
        target: `dr:${plan.drHostId}`,
        targetHandle: guestHandle(plan.id, vmid),
        data: {
          plan,
          guest: copy(guestOf(plan.primaryHostId, vmid), vmid, 'standby'),
          replication: plan.guests.find((g) => g.vmid === vmid),
          primaryHostname: hosts.get(plan.primaryHostId)!.hostname,
          drHostname: hosts.get(plan.drHostId)!.hostname,
        },
      })),
    )
  return { nodes, edges, height }
}

// How a plan's edge looks: its color, label, and whether (and which way)
// data pulses along it.
export type LinkState = {
  tone: Tone
  label: string
  dashed: boolean
  flow: 'forward' | 'reverse' | null
}

// guestLink is a plan's link state for one guest: data only pulses along
// the lines of guests being copied, when the portal knows which.
export function guestLink(plan: OverviewPlan, replication?: OverviewGuestReplication): LinkState {
  const st = linkState(plan)
  if (st.flow && plan.state === PlanState.ACTIVE && plan.guests.length > 0 && !replication?.transferring) {
    return { ...st, flow: null }
  }
  return st
}

export function linkState(plan: OverviewPlan): LinkState {
  switch (plan.state) {
    case PlanState.DRAFT:
      return { tone: 'neutral', label: 'Draft: not replicating', dashed: true, flow: null }
    case PlanState.PAUSED:
      return { tone: 'neutral', label: 'Paused', dashed: true, flow: null }
    case PlanState.FAILING_OVER:
      return { tone: 'info', label: 'Failing over', dashed: false, flow: 'forward' }
    case PlanState.FAILED_OVER:
      return { tone: 'warning', label: 'Failed over: running on the DR host', dashed: true, flow: null }
    case PlanState.FAILING_BACK:
      return { tone: 'info', label: 'Failing back', dashed: false, flow: plan.transfer ? 'reverse' : null }
  }
  const h = healthStates[plan.health?.state ?? HealthState.UNSPECIFIED]
  const rpo = plan.health?.rpoAgeSeconds ? `RPO ${formatDuration(plan.health.rpoAgeSeconds)}` : ''
  let label = [h.label, rpo].filter(Boolean).join(' · ')
  const t = plan.transfer
  if (t) {
    const pct = t.bytesExpected > 0n ? ` ${Math.floor((Number(t.bytesDone) / Number(t.bytesExpected)) * 100)}%` : ''
    label = `Replicating${pct} · ${rpo || h.label}`
  }
  return { tone: h.tone, label: label || 'Waiting for status', dashed: false, flow: t ? 'forward' : null }
}

// CSS colors for tones, for SVG strokes.
export const toneColor: Record<Tone, string> = {
  success: 'var(--success)',
  warning: 'var(--warning)',
  destructive: 'var(--destructive)',
  info: 'var(--info)',
  neutral: 'var(--muted-foreground)',
}
