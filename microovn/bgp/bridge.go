package bgp

import (
	"context"
	"fmt"
	"net/netip"
	"strconv"
	"strings"

	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/logger"
	microTypes "github.com/canonical/microcluster/v3/microcluster/types"

	"github.com/canonical/microovn/microovn/api/types"
	ovnCmd "github.com/canonical/microovn/microovn/ovn/cmd"
)

// BgpBridgeAttachedTag is the Open_vSwitch external-id key that records the
// comma-separated list of OVS bridges this chassis has attached BIRD to via the
// bridge-peering path. It is a distinct journal from BgpAttachedTag (which
// records attach LRP names), so an LRP name can never collide with a bridge
// name in the ownership journal.
const BgpBridgeAttachedTag = "microovn-bgp-bridge-attached"

// bridgePeersJournalPrefix is the Open_vSwitch external-id key prefix (suffixed
// by the bridge name) that records the eBGP peers microovn added on-link /32
// routes for. Detach reads it back so it removes only those specific peer
// routes — never every /32 on the bridge, and never the owner's bridge IPv4
// (which netplan/MaaS declared and microovn only ensured, never added).
const bridgePeersJournalPrefix = "microovn-bgp-bridge-peers."

// bridgeTarget is the resolved bridge-peering target for a single OVS bridge
// carrying external-ids:microovn-bgp-peers. Unlike the attach path there is no
// veth, no routing-protocol-redirect and no VRF: BIRD runs directly on the
// bridge in the main network namespace and publishes BGP-learned routes into
// the topology owner's dynamic-routing learn table.
type bridgeTarget struct {
	// Bridge is the OVS bridge BIRD peers over (its name is both the BIRD
	// `interface` and the dynamic-routing-port-name anchor).
	Bridge string
	// LocalIP is the local IPv4 transit address on the bridge (numbered, /32
	// point-to-point on-link). The zero value means unnumbered, which is not
	// implemented yet (structure is in place as a small extension).
	LocalIP netip.Addr
	// Peers are the eBGP peers from external-ids:microovn-bgp-peers.
	Peers []types.Peer
	// Router is the anchor logical router owning the LRP (derived).
	Router string
	// RouterPort is the anchor LRP (the one carrying
	// options:dynamic-routing-port-name).
	RouterPort string
	// FabricMAC is the anchor LRP's MAC — the chassis fabric LRP the
	// bridge-peering steering rewrites the FIP frame's destination to (the FIP
	// frame arrives on the bridge with the bridge MAC, which OVN won't route
	// otherwise). Read from the LRP's mac column.
	FabricMAC string
	// PortName is the LRP's options:dynamic-routing-port-name value (owner-set,
	// NOT a value microovn recomputes). It is the key of the chassis-local
	// dynamic-routing-port-mapping entry that ties the LRP to this bridge.
	PortName string
}

// bridgeConfig is the resolved, chassis-wide desired bridge-peering state. It
// shares the chassis-wide BGP knobs (router-id/ASN/advertise-table/import
// filter) with the attach path, but resolves its own learn table (the anchor
// router's dynamic-routing-vrf-id).
type bridgeConfig struct {
	RouterID       string
	LocalASN       uint32
	AdvertiseTable uint32
	LearnTable     uint32
	ImportPolicy   importPolicy
	Targets        []bridgeTarget
	// Underlay is the composed host/fabric underlay (optional), referenced by
	// the shared render.
	Underlay *UnderlayConfig
}

// bridgeLearnFilter is the BIRD filter that selects BGP-learned routes for
// export into the bridge-peering learn table (the topology owner's
// dynamic-routing table). It is used both as the export filter of the
// bridge-peering pipe and as the advertisements kernel export when the
// advertise table collapses into the bridge learn table. Unlike the attach
// path there is no import-policy passthrough: the BGP import filter already
// restricted what reaches BIRD, so every RTS_BGP route is exported.
const bridgeLearnFilter = "if source = RTS_BGP then accept; reject;"

// ownedBridgeTargets returns the bridge names this chassis has recorded as
// bridge-peered in the local OVS ownership journal.
func ownedBridgeTargets(ctx context.Context, s microTypes.State) ([]string, error) {
	return ownedPortsByTag(ctx, s, BgpBridgeAttachedTag)
}

// addOwnedBridge records bridge in the local ownership journal, idempotently.
func addOwnedBridge(ctx context.Context, s microTypes.State, bridge string) error {
	return addOwnedPortByTag(ctx, s, BgpBridgeAttachedTag, bridge)
}

// removeOwnedBridge drops bridge from the local ownership journal.
func removeOwnedBridge(ctx context.Context, s microTypes.State, bridge string) error {
	return removeOwnedPortByTag(ctx, s, BgpBridgeAttachedTag, bridge)
}

// discoverBridgeTargets scans the local OVS DB for bridges carrying
// external-ids:microovn-bgp-peers and resolves them into bridge targets. It
// returns the successfully resolved targets plus every bridge carrying the
// intent key ("tagged"), so the reconciler can tell an affirmatively-removed
// intent (bridge no longer tagged, detach) apart from a transient resolution
// error (bridge stays tagged, keep last-good BIRD). Bridges are chassis-local,
// so there is no "foreign" set like the attach path.
func discoverBridgeTargets(ctx context.Context, s microTypes.State) (targets []bridgeTarget, tagged []string, err error) {
	out, err := ovnCmd.VSCtl(ctx, s, "--bare", "--columns", "name", "find", "bridge")
	if err != nil {
		return nil, nil, err
	}
	for _, name := range parseOvnFind(out) {
		peersRaw, err := VsctlGetIfExists(ctx, s, "bridge", name, "external-ids", BgpPeersKey)
		if err != nil {
			logger.Warnf("Skipping bridge-peering target %q: %v", name, err)
			continue
		}
		if strings.TrimSpace(peersRaw) == "" {
			continue
		}
		tagged = append(tagged, name)
		target, err := resolveBridgeTarget(ctx, s, name, peersRaw)
		if err != nil {
			logger.Warnf("Skipping bridge-peering target %q: %v", name, err)
			continue
		}
		targets = append(targets, target)
	}
	return targets, tagged, nil
}

// resolveBridgeTarget resolves a single bridge carrying the peers intent into a
// bridgeTarget.
//
// Anchor contract (forced): the anchor LRP's options:dynamic-routing-port-name
// MUST equal the bridge name exactly. This is how Neutron ties an addressless
// (numbered-under-Neutron) LRP to the host bridge BIRD peers on, and it is a
// deliberate v1 contract, not an assumption or a value microovn derives from a
// bridge walk. The bridge name is therefore both the `find` key and the
// dynamic-routing-port-mapping key, so northd's route learning keys off the
// exact same string.
func resolveBridgeTarget(ctx context.Context, s microTypes.State, bridge, peersRaw string) (bridgeTarget, error) {
	target := bridgeTarget{Bridge: bridge}

	peers, err := types.ParsePeers(peersRaw)
	if err != nil {
		return target, fmt.Errorf("bridge %s has invalid %s: %w", bridge, BgpPeersKey, err)
	}
	if len(peers) == 0 {
		return target, fmt.Errorf("bridge %s has no %s peers", bridge, BgpPeersKey)
	}
	target.Peers = peers

	// The bridge name is the anchor (forced contract): find the LRP whose
	// owner-set dynamic-routing-port-name equals it exactly.
	lrpOut, err := ovnCmd.NBCtlCluster(ctx, s, ovnCmd.DefaultDBStateWait, "--bare", "--columns=name",
		"find", "Logical_Router_Port", "options:dynamic-routing-port-name="+bridge)
	if err != nil {
		return target, err
	}
	lrps := parseOvnFind(lrpOut)
	local := chassisScopedLRPs(lrps, s.Name(), func(lrp string) (string, string, error) {
		return resolveTargetRouter(ctx, s, lrp)
	}, logger.Warnf)
	if len(local) == 0 {
		return target, fmt.Errorf("no anchor LRP for bridge %q pinned to this chassis %q", bridge, s.Name())
	}
	if len(local) > 1 {
		return target, fmt.Errorf("multiple anchor LRPs for bridge %q pinned to this chassis %q: %v", bridge, s.Name(), local)
	}
	target.RouterPort = local[0]

	// The port-name is read back from the LRP (owner-set), not recomputed, so
	// the dynamic-routing-port-mapping key always matches northd's expectation.
	pn, err := nbGetIfExists(ctx, s, "Logical_Router_Port", target.RouterPort, "options:dynamic-routing-port-name")
	if err != nil {
		return target, err
	}
	if v := strings.TrimSpace(pn); v == "" {
		return target, fmt.Errorf("router port %s has no dynamic-routing-port-name", target.RouterPort)
	} else {
		target.PortName = v
	}

	router, chassis, err := resolveTargetRouter(ctx, s, target.RouterPort)
	if err != nil {
		return target, err
	}
	if chassis != "" && chassis != s.Name() {
		return target, fmt.Errorf("bridge %s anchor router %s is pinned to chassis %q", bridge, router, chassis)
	}
	target.Router = router

	// The anchor LRP's MAC is the chassis fabric LRP the steering datapath
	// rewrites the FIP frame's destination to.
	mac, err := nbGetIfExists(ctx, s, "Logical_Router_Port", target.RouterPort, "mac")
	if err != nil {
		return target, err
	}
	target.FabricMAC = strings.ToLower(strings.TrimSpace(mac))

	// Numbered: read the local transit IPv4 from the bridge. Unnumbered (no
	// IPv4 peer) is deferred and reported as a skip by the caller.
	if hasIPv4Peer(peers) {
		local, err := bridgeIPv4(ctx, bridge)
		if err != nil {
			return target, err
		}
		target.LocalIP = local
	}

	return target, nil
}

// chassisScopedLRPs filters candidate LRPs to those whose owning router is
// pinned to the local chassis. On a multi-chassis cluster every chassis's
// bridge-peering anchor LRP carries the same owner-set
// options:dynamic-routing-port-name (the bridge name is host-local), so the NB
// `find` returns one candidate per chassis; only the one whose router is pinned
// here belongs to this chassis. resolve maps a candidate LRP name to its owning
// router and chassis; a non-nil error means the candidate cannot be resolved and
// is skipped (reported via logf). It is kept pure (no OVN/state access) so the
// selection is unit-testable.
func chassisScopedLRPs(candidates []string, localChassis string, resolve func(lrp string) (router, chassis string, err error), logf func(string, ...any)) []string {
	var local []string
	for _, lrp := range candidates {
		_, chassis, err := resolve(lrp)
		if err != nil {
			logf("Skipping bridge-peering anchor LRP %q: %v", lrp, err)
			continue
		}
		if chassis == localChassis {
			local = append(local, lrp)
		}
	}
	return local
}

// bridgeIPv4 returns the single IPv4 address on a bridge (the local transit
// address). The numbered bridge-peering path requires exactly one IPv4 (the
// netplan 10.0.0.1/32 convention).
func bridgeIPv4(ctx context.Context, bridge string) (netip.Addr, error) {
	cidrs, err := ifaceIPv4CIDRs(ctx, bridge)
	if err != nil {
		return netip.Addr{}, err
	}
	var addrs []netip.Addr
	for _, cidr := range cidrs {
		prefix, err := netip.ParsePrefix(cidr)
		if err != nil {
			continue
		}
		if a := prefix.Addr(); a.Is4() {
			addrs = append(addrs, a)
		}
	}
	switch len(addrs) {
	case 0:
		return netip.Addr{}, fmt.Errorf("bridge %s has no IPv4 address", bridge)
	case 1:
		return addrs[0], nil
	default:
		return netip.Addr{}, fmt.Errorf("bridge %s has %d IPv4 addresses (%v); expected exactly one", bridge, len(addrs), addrs)
	}
}

// validateBridgeAddressing validates the resolved peer/addressing state of a
// single bridge-peering uplink. Numbered is the /32 point-to-point on-link
// mode: the peer is IPv4 and may be anywhere (not necessarily within the
// local's /32), so there is no subnet-containment check — only that it is IPv4
// and distinct from the local address.
func validateBridgeAddressing(peers []types.Peer, localIP netip.Addr, localASN uint32) error {
	if len(peers) == 0 {
		return fmt.Errorf("no %s peers", BgpPeersKey)
	}
	for _, p := range peers {
		if p.ASN == 0 || p.ASN == localASN {
			return fmt.Errorf("invalid peer ASN %d", p.ASN)
		}
	}

	if !localIP.IsValid() {
		return fmt.Errorf("unnumbered bridge-peering is not yet supported (only numbered IPv4)")
	}

	for _, p := range peers {
		peer, err := netip.ParseAddr(p.Address)
		if err != nil {
			return fmt.Errorf("peer %q is not a valid address", p.Address)
		}
		if !peer.Is4() {
			return fmt.Errorf("numbered bridge-peering requires IPv4 peers, got %q", p.Address)
		}
		if peer == localIP {
			return fmt.Errorf("peer %s collides with the local transit address %s", peer, localIP)
		}
	}
	return nil
}

// resolveBridgeLearnTable resolves the single learn-table id for this chassis's
// bridge-peering targets, mirroring resolveChassisLearnTable but over the
// anchor routers. A router with an owner-set vrf-id (or an already-enabled
// dynamic-routing tunnel_key) pins the value; otherwise microovn defaults to
// the Neutron chassis-router convention (10).
func resolveBridgeLearnTable(ctx context.Context, s microTypes.State, targets []bridgeTarget) (uint32, error) {
	var learn uint32
	for _, t := range targets {
		id, known, err := knownLearnTable(ctx, s, t.Router)
		if err != nil {
			return 0, err
		}
		if !known {
			continue
		}
		if learn == 0 {
			learn = id
		} else if id != learn {
			return 0, fmt.Errorf("bridge-peering targets span multiple VRF tables (%d and %d); single VRF per chassis is required", id, learn)
		}
	}
	if learn != 0 {
		return learn, nil
	}
	return defaultLearnTable, nil
}

// ownBridgeDynamicRouting sets the dynamic-routing plumbing microovn owns for
// bridge-peering. Unlike the attach path there is no VRF and no
// dynamic-routing-maintain-vrf/port-name to own: only the router-level
// dynamic-routing=true and (when absent) the learn-table vrf-id, using the same
// journal keys so detach restores them exactly as it would an attach.
func ownBridgeDynamicRouting(ctx context.Context, s microTypes.State, cfg bridgeConfig, target bridgeTarget) error {
	rKey := attachOrigDynamicRouting + target.Router
	if err := ownOption(ctx, s, rKey, "Logical_Router", target.Router, "dynamic-routing", "true"); err != nil {
		return fmt.Errorf("failed to set dynamic-routing on router %s: %w", target.Router, err)
	}

	// dynamic-routing-vrf-id is respected when the owner set one; it is written
	// only when absent so a deployment can pin a deterministic learn-table.
	if current, err := nbGetIfExists(ctx, s, "Logical_Router", target.Router, "options:dynamic-routing-vrf-id"); err != nil {
		return err
	} else if strings.TrimSpace(current) == "" {
		if err := ownOption(ctx, s, attachOrigVrfID+target.Router, "Logical_Router", target.Router, "dynamic-routing-vrf-id", strconv.FormatUint(uint64(cfg.LearnTable), 10)); err != nil {
			return fmt.Errorf("failed to set dynamic-routing-vrf-id on router %s: %w", target.Router, err)
		}
	}

	return nil
}

// bridgeConverged reports whether a bridge-peering target is fully in place: the
// bridge carries the local /32, each peer has an on-link /32 route in the main
// table, the router plumbing is present and the dynamic-routing-port-mapping
// entry maps the port-name to the bridge.
func bridgeConverged(ctx context.Context, s microTypes.State, cfg bridgeConfig, target bridgeTarget) bool {
	want := target.LocalIP.String() + "/32"
	cidrs, err := ifaceIPv4CIDRs(ctx, target.Bridge)
	if err != nil || !stringSliceContains(cidrs, want) {
		return false
	}

	for _, p := range target.Peers {
		present, err := ifaceOnlinkRoutePresent(ctx, target.Bridge, p.Address, 0)
		if err != nil || !present {
			return false
		}
	}

	if dr, err := nbGetIfExists(ctx, s, "Logical_Router", target.Router, "options:dynamic-routing"); err != nil || strings.TrimSpace(dr) != "true" {
		return false
	}
	if vrf, err := nbGetIfExists(ctx, s, "Logical_Router", target.Router, "options:dynamic-routing-vrf-id"); err != nil || strings.TrimSpace(vrf) != strconv.FormatUint(uint64(cfg.LearnTable), 10) {
		return false
	}

	mapping, err := VsctlGetIfExists(ctx, s, "Open_vSwitch", ".", "external-ids", "dynamic-routing-port-mapping")
	if err != nil || !mappingContains(mapping, target.PortName, target.Bridge) {
		return false
	}

	return true
}

// stringSliceContains reports whether s contains want (exact match).
func stringSliceContains(s []string, want string) bool {
	for _, v := range s {
		if v == want {
			return true
		}
	}
	return false
}

// ifaceOnlinkRoutePresent reports whether an on-link /32 route to peer exists on
// iface. When table is 0 the main table is inspected; otherwise the specific
// routing table is inspected (mirrors the attach on-link route check).
func ifaceOnlinkRoutePresent(ctx context.Context, iface, peer string, table uint32) (bool, error) {
	args := []string{"-o", "route", "show", "dev", iface}
	if table != 0 {
		args = []string{"-o", "route", "show", "table", strconv.FormatUint(uint64(table), 10), "dev", iface}
	}
	out, err := shared.RunCommand(ctx, "ip", args...)
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		prefix := fields[0]
		if slash := strings.IndexByte(prefix, '/'); slash >= 0 {
			prefix = prefix[:slash]
		}
		if prefix == peer {
			return true, nil
		}
	}
	return false, nil
}

// bridgeUplink brings a single bridge-peering target in line: it records
// ownership, owns the dynamic-routing plumbing, ensures the local /32 and the
// on-link peer /32 routes exist in the main table, and writes the
// dynamic-routing-port-mapping entry. It is idempotent and converge-on-change.
func bridgeUplink(ctx context.Context, s microTypes.State, cfg bridgeConfig, target bridgeTarget) error {
	if bridgeConverged(ctx, s, cfg, target) {
		return nil
	}

	// Record ownership FIRST so a later transient failure is retried next tick
	// rather than leaving a half-built target untracked. The peers are journaled
	// alongside the ownership so detach can remove exactly the on-link routes
	// microovn added, even after the owner removes the peers external-id.
	if err := addOwnedBridge(ctx, s, target.Bridge); err != nil {
		return err
	}
	if err := ownBridgePeers(ctx, s, target.Bridge, target.Peers); err != nil {
		return err
	}

	if err := ownBridgeDynamicRouting(ctx, s, cfg, target); err != nil {
		return err
	}

	if err := bridgeAddress(ctx, s, target); err != nil {
		return err
	}

	if err := updatePortMapping(ctx, s, target.PortName, target.Bridge); err != nil {
		return err
	}

	return nil
}

// bridgeAddress ensures the bridge is up, the local /32 and the on-link peer
// /32 routes exist on it in the MAIN table (no VRF). The address add is
// existence-checked (netplan may already have placed the /32); the peer routes
// use `ip route replace`, which is idempotent. `ip route replace` requires the
// device to be up, so the bridge is brought up first.
func bridgeAddress(ctx context.Context, s microTypes.State, target bridgeTarget) error {
	if _, err := shared.RunCommand(ctx, "ip", "link", "set", "dev", target.Bridge, "up"); err != nil {
		return fmt.Errorf("failed to bring up %s: %w", target.Bridge, err)
	}

	want := target.LocalIP.String() + "/32"
	cidrs, err := ifaceIPv4CIDRs(ctx, target.Bridge)
	if err != nil {
		return err
	}
	if !stringSliceContains(cidrs, want) {
		if _, err := shared.RunCommand(ctx, "ip", "addr", "add", want, "dev", target.Bridge); err != nil {
			return fmt.Errorf("failed to add %s to %s: %w", want, target.Bridge, err)
		}
	}

	for _, p := range target.Peers {
		if _, err := shared.RunCommand(ctx, "ip", "route", "replace", p.Address+"/32", "dev", target.Bridge); err != nil {
			return fmt.Errorf("failed to add on-link route to peer %s on %s: %w", p.Address, target.Bridge, err)
		}
	}
	return nil
}

// detachBridgeTarget removes the resources created for a single bridge-peering
// target. The bridge is torn down by name (from the ownership journal); the
// anchor router is resolved best-effort so the dynamic-routing plumbing can be
// restored even if the owner is mid-delete, while the addressing/port-mapping
// cleanup never depends on the LRP still existing.
func detachBridgeTarget(ctx context.Context, s microTypes.State, bridge string) error {
	// Resolve the anchor router best-effort (the owner may already have deleted
	// the LRP/router); a failed resolve must not block the local teardown.
	router := ""
	if lrpOut, err := ovnCmd.NBCtlCluster(ctx, s, ovnCmd.DefaultDBStateWait, "--bare", "--columns=name",
		"find", "Logical_Router_Port", "options:dynamic-routing-port-name="+bridge); err == nil {
		if lrps := parseOvnFind(lrpOut); len(lrps) > 0 {
			if local := chassisScopedLRPs(lrps, s.Name(), func(lrp string) (string, string, error) {
				return resolveTargetRouter(ctx, s, lrp)
			}, logger.Warnf); len(local) > 0 {
				if r, _, err := resolveTargetRouter(ctx, s, local[0]); err == nil {
					router = r
				}
			}
		}
	}

	removeBridgePeerRoutes(ctx, s, bridge)
	clearBridgePeers(ctx, s, bridge)

	// Remove the operator-bridge steering flows installed for this bridge; the
	// operator's bridge and any non-MicroOVN ports/flows are left untouched.
	clearBridgeSteerFlows(ctx, bridge)

	if err := updatePortMapping(ctx, s, bridge, ""); err != nil {
		return err
	}

	if err := removeOwnedBridge(ctx, s, bridge); err != nil {
		return err
	}

	if router != "" {
		return restoreBridgeDynamicRouting(ctx, s, router)
	}
	return nil
}

// joinPeers renders peers in the same "<asn>@<addr>" comma-separated form that
// types.ParsePeers accepts, so the journaled list round-trips losslessly.
func joinPeers(peers []types.Peer) string {
	parts := make([]string, len(peers))
	for i, p := range peers {
		parts[i] = fmt.Sprintf("%d@%s", p.ASN, p.Address)
	}
	return strings.Join(parts, ",")
}

// ownBridgePeers journals the peers microovn is about to add on-link /32 routes
// for, so detach can remove exactly those routes after the owner deletes the
// peers external-id. Idempotent (the reconciler re-runs it verbatim every
// non-converged tick, and a changed peer list is simply overwritten).
func ownBridgePeers(ctx context.Context, s microTypes.State, bridge string, peers []types.Peer) error {
	if _, err := ovnCmd.VSCtl(ctx, s, "set", "Open_vSwitch", ".", "external_ids:"+bridgePeersJournalPrefix+bridge+"="+joinPeers(peers)); err != nil {
		return fmt.Errorf("failed to journal peers for bridge %s: %w", bridge, err)
	}
	return nil
}

// clearBridgePeers drops the per-bridge peers journal entry after detach.
func clearBridgePeers(ctx context.Context, s microTypes.State, bridge string) {
	if _, err := ovnCmd.VSCtl(ctx, s, "remove", "Open_vSwitch", ".", "external_ids", bridgePeersJournalPrefix+bridge); err != nil {
		logger.Warnf("Failed to clear journaled peers for bridge %s: %v", bridge, err)
	}
}

// removeBridgePeerRoutes removes only the on-link /32 routes microovn added for
// a bridge's peers, as recorded in the peers journal. It deliberately does NOT
// remove every /32 on the bridge, and it does NOT remove the bridge's IPv4: the
// operator owns that address (declared via netplan/MaaS), and microovn only
// ensures it is present, never adds it. Per-route failures are logged, not
// fatal, so a bridge the operator is already tearing down never wedges detach.
func removeBridgePeerRoutes(ctx context.Context, s microTypes.State, bridge string) {
	raw, err := VsctlGetIfExists(ctx, s, "Open_vSwitch", ".", "external-ids", bridgePeersJournalPrefix+bridge)
	if err != nil {
		logger.Warnf("Failed to read journaled peers for bridge %s: %v", bridge, err)
		return
	}
	if strings.TrimSpace(raw) == "" {
		return
	}
	peers, err := types.ParsePeers(raw)
	if err != nil {
		logger.Warnf("Failed to parse journaled peers for bridge %s (%q): %v", bridge, raw, err)
		return
	}
	for _, p := range peers {
		if _, err := shared.RunCommand(ctx, "ip", "route", "del", p.Address+"/32", "dev", bridge); err != nil {
			logger.Warnf("Failed to remove on-link route to peer %s from %s: %v", p.Address, bridge, err)
		}
	}
}

// restoreBridgeDynamicRouting restores the dynamic-routing plumbing microovn
// owned for a bridge-peering router: dynamic-routing and dynamic-routing-vrf-id.
// These are the same journal keys the attach path uses (keyed by router name), so
// restoreOption/clearOptionJournal behave identically. The LRP-level
// dynamic-routing-port-name is owner-set and is never touched.
func restoreBridgeDynamicRouting(ctx context.Context, s microTypes.State, router string) error {
	rKey := attachOrigDynamicRouting + router
	if owned, err := restoreOption(ctx, s, rKey, "Logical_Router", router, "dynamic-routing"); err != nil {
		return err
	} else if owned {
		if err := clearOptionJournal(ctx, s, rKey); err != nil {
			return err
		}
	}

	vKey := attachOrigVrfID + router
	if owned, err := restoreOption(ctx, s, vKey, "Logical_Router", router, "dynamic-routing-vrf-id"); err != nil {
		return err
	} else if owned {
		if err := clearOptionJournal(ctx, s, vKey); err != nil {
			return err
		}
	}
	return nil
}

// bridgeMappingIsOurs reports whether the chassis-local
// dynamic-routing-port-mapping still maps a bridge's port-name to itself, i.e. a
// previous bridgeUplink succeeded and the target is (or was) ours. mirrors
// attachRedirectIsOurs for the attach render guard.
func bridgeMappingIsOurs(ctx context.Context, s microTypes.State, bridge string) (bool, error) {
	mapping, err := VsctlGetIfExists(ctx, s, "Open_vSwitch", ".", "external-ids", "dynamic-routing-port-mapping")
	if err != nil {
		return false, err
	}
	return mappingContains(mapping, bridge, bridge), nil
}

// bridgeBgpBlock renders one numbered bridge-peering BGP session. It mirrors the
// attach numbered block but runs in the main namespace (no `vrf` directive) and
// pins the peer with `interface` + `onlink yes` because the local is a /32
// point-to-point address with no shared subnet.
func bridgeBgpBlock(i, j int, localASN uint32, importLine string, target bridgeTarget, p types.Peer) string {
	return fmt.Sprintf(`protocol bgp uplink_%d_peer_%d {
 interface "%s";
 local as %d;
 local %s;
 neighbor %s as %d;
 onlink yes;
 ipv4 {
  next hop self;
  %s
  export filter {
   if proto = "advertisements" && net.len = 32 && defined(krt_metric) then {
    bgp_med = krt_metric;
    accept;
   }
   reject;
  };
 };
 bfd { passive yes; };
}
`, i, j, target.Bridge, localASN, target.LocalIP, p.Address, p.ASN, importLine)
}

// bridgeBirdConfig renders the BIRD configuration for a standalone (bridge-only)
// bridge-peering node. The unified render composes it with attach when both are
// active.
func bridgeBirdConfig(cfg bridgeConfig) string {
	return renderBirdConfig(nil, &cfg)
}
