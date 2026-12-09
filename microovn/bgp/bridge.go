package bgp

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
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

// bridgePeersDiscover is the "discover" sentinel value for the
// microovn-bgp-peers external-id: BIRD discovers the ToR's link-local address
// from the Router Advertisements it receives on the bridge, then spawns an
// unnumbered IPv6 eBGP session to it (RFC 8950 extended next hop for IPv4).
const bridgePeersDiscover = "discover"

// bridgePeersKeyRegexp matches a microovn-bgp-peers[.<vlan>] external-id key
// inside an OVS external_ids map string. OVS renders a string value bare when it
// is identifier-safe (letters/digits/_/-/., not leading with a digit) and
// double-quoted otherwise, so an implicit value like "discover" is bare while a
// numbered peer list ("65000@10.0.0.2,65001@10.0.0.3", which contains '@' and
// ',') is quoted. Group 1 is the dotted suffix ("" for the un-suffixed form),
// group 2 its contents, group 3 the quoted value, group 4 the bare value.
var bridgePeersKeyRegexp = regexp.MustCompile(`microovn-bgp-peers(\.([^=\s]*))?\s*=\s*(?:"([^"]*)"|([^,}]+))`)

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
	// Vlan is the per-VLAN provider the target peers over, parsed from the
	// ".<vlan>" suffix of the microovn-bgp-peers key. Zero is the un-suffixed
	// (back-compat, single-provider) form; a positive value scopes the target
	// to the <bridge>.<vlan> subinterface and a peers_<vlan> neighbour table.
	Vlan int
	// LocalIP is the local IPv4 transit address on the bridge (numbered, /32
	// point-to-point on-link). The zero value means unnumbered (discover: BIRD
	// unlocks the ToR's link-local from Router Advertisements).
	LocalIP netip.Addr
	// Discover is true when external-ids:microovn-bgp-peers is the "discover"
	// sentinel: the uplink is unnumbered and BIRD discovers the ToR from its
	// Router Advertisements instead of a declared peer.
	Discover bool
	// Peers are the eBGP peers from external-ids:microovn-bgp-peers (numbered
	// only; empty for discover).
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
	// LocalASN is a per-VLAN ASN override from the bridge's
	// microovn-bgp-asn.<vlan> external-id (0 = the chassis-global ASN).
	LocalASN uint32
	// AdvertiseTable is a per-VLAN advertise-table override from the bridge's
	// microovn-bgp-advertise-table.<vlan> external-id (0 = chassis-global).
	AdvertiseTable uint32
	// ImportPolicy is a per-VLAN import-filter override from the bridge's
	// microovn-bgp-import-filter.<vlan> external-id. ImportSet reports whether
	// an override was actually declared (so "default" is distinguishable from
	// unset).
	ImportPolicy importPolicy
	ImportSet    bool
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
// external-ids:microovn-bgp-peers[.<vlan>] and resolves them into bridge
// targets (one per provider VLAN). It returns the successfully resolved targets
// plus every bridge carrying the intent key ("tagged"), so the reconciler can
// tell an affirmatively-removed intent (bridge no longer tagged, detach) apart
// from a transient resolution error (bridge stays tagged, keep last-good BIRD).
// Bridges are chassis-local, so there is no "foreign" set like the attach path.
func discoverBridgeTargets(ctx context.Context, s microTypes.State) (targets []bridgeTarget, tagged []string, err error) {
	out, err := ovnCmd.VSCtl(ctx, s, "--bare", "--columns", "name", "find", "bridge")
	if err != nil {
		return nil, nil, err
	}
	for _, name := range parseOvnFind(out) {
		extIDs, err := VsctlGetIfExists(ctx, s, "bridge", name, "external-ids", "")
		if err != nil {
			logger.Warnf("Skipping bridge-peering target %q: %v", name, err)
			continue
		}
		entries, err := parseBridgePeersKeys(extIDs)
		if err != nil {
			logger.Warnf("Skipping bridge-peering target %q: %v", name, err)
			continue
		}
		if len(entries) == 0 {
			continue
		}
		tagged = append(tagged, name)

		// The anchor (LRP/router/MAC/port-name) is resolved once per bridge and
		// shared by every provider VLAN target.
		anchor, err := resolveBridgeAnchor(ctx, s, name)
		if err != nil {
			logger.Warnf("Skipping bridge-peering target %q: %v", name, err)
			continue
		}
		for _, entry := range entries {
			target, err := resolveBridgeTarget(ctx, s, name, entry.vlan, entry.value, anchor)
			if err != nil {
				logger.Warnf("Skipping bridge-peering target %q: %v", name, err)
				continue
			}
			targets = append(targets, target)
		}
	}
	return targets, tagged, nil
}

// bridgePeersEntry is a single microovn-bgp-peers[.<vlan>] external-id resolved
// from a bridge: the provider VLAN (0 = un-suffixed) and its raw value.
type bridgePeersEntry struct {
	vlan  int
	value string
}

// parseBridgePeersKeys parses a bridge's external_ids map string for every
// microovn-bgp-peers[.<vlan>] key. The un-suffixed key is the back-compat,
// single-provider form; a ".<vlan>" suffix scopes the entry to a provider VLAN.
// The suffix must be a bare integer; an empty suffix is rejected. The returned
// entries are unique per-VLAN (the first occurrence of a duplicated VLAN wins).
func parseBridgePeersKeys(extIDs string) ([]bridgePeersEntry, error) {
	matches := bridgePeersKeyRegexp.FindAllStringSubmatch(extIDs, -1)
	var entries []bridgePeersEntry
	seen := map[int]bool{}
	for _, m := range matches {
		vlan := 0
		if m[1] != "" {
			if m[2] == "" {
				return nil, fmt.Errorf("%s key has an empty VLAN suffix (must be a bare integer)", BgpPeersKey)
			}
			v, err := strconv.Atoi(m[2])
			if err != nil || v < 0 {
				return nil, fmt.Errorf("%s VLAN suffix %q is not a bare integer", BgpPeersKey, m[2])
			}
			vlan = v
		}
		if seen[vlan] {
			continue
		}
		seen[vlan] = true
		value := m[3] // quoted value
		if value == "" {
			value = m[4] // bare (identifier-safe) value
		}
		if value = strings.TrimSpace(value); value != "" {
			entries = append(entries, bridgePeersEntry{vlan: vlan, value: value})
		}
	}
	return entries, nil
}

// bridgeAnchor is the per-bridge anchor state shared by every provider VLAN
// target on a bridge.
type bridgeAnchor struct {
	Router     string
	RouterPort string
	FabricMAC  string
	PortName   string
}

// resolveBridgeAnchor resolves the anchor LRP/router for a bridge, independent
// of any specific provider VLAN.
//
// Anchor contract (forced): the anchor LRP's options:dynamic-routing-port-name
// MUST equal the bridge name exactly. This is how Neutron ties an addressless
// (numbered-under-Neutron) LRP to the host bridge BIRD peers on, and it is a
// deliberate v1 contract, not an assumption or a value microovn derives from a
// bridge walk. The bridge name is therefore both the `find` key and the
// dynamic-routing-port-mapping key, so northd's route learning keys off the
// exact same string.
func resolveBridgeAnchor(ctx context.Context, s microTypes.State, bridge string) (bridgeAnchor, error) {
	var anchor bridgeAnchor

	lrpOut, err := ovnCmd.NBCtlCluster(ctx, s, ovnCmd.DefaultDBStateWait, "--bare", "--columns=name",
		"find", "Logical_Router_Port", "options:dynamic-routing-port-name="+bridge)
	if err != nil {
		return anchor, err
	}
	lrps := parseOvnFind(lrpOut)
	local := chassisScopedLRPs(lrps, s.Name(), func(lrp string) (string, string, error) {
		return resolveTargetRouter(ctx, s, lrp)
	}, logger.Warnf)
	if len(local) == 0 {
		return anchor, fmt.Errorf("no anchor LRP for bridge %q pinned to this chassis %q", bridge, s.Name())
	}
	if len(local) > 1 {
		return anchor, fmt.Errorf("multiple anchor LRPs for bridge %q pinned to this chassis %q: %v", bridge, s.Name(), local)
	}
	anchor.RouterPort = local[0]

	// The port-name is read back from the LRP (owner-set), not recomputed, so
	// the dynamic-routing-port-mapping key always matches northd's expectation.
	pn, err := nbGetIfExists(ctx, s, "Logical_Router_Port", anchor.RouterPort, "options:dynamic-routing-port-name")
	if err != nil {
		return anchor, err
	}
	if v := strings.TrimSpace(pn); v == "" {
		return anchor, fmt.Errorf("router port %s has no dynamic-routing-port-name", anchor.RouterPort)
	} else {
		anchor.PortName = v
	}

	router, chassis, err := resolveTargetRouter(ctx, s, anchor.RouterPort)
	if err != nil {
		return anchor, err
	}
	if chassis != "" && chassis != s.Name() {
		return anchor, fmt.Errorf("bridge %s anchor router %s is pinned to chassis %q", bridge, router, chassis)
	}
	anchor.Router = router

	// The anchor LRP's MAC is the chassis fabric LRP the steering datapath
	// rewrites the FIP frame's destination to.
	mac, err := nbGetIfExists(ctx, s, "Logical_Router_Port", anchor.RouterPort, "mac")
	if err != nil {
		return anchor, err
	}
	anchor.FabricMAC = strings.ToLower(strings.TrimSpace(mac))

	return anchor, nil
}

// resolveBridgeTarget resolves a single provider VLAN target on a bridge. The
// anchor facts are shared across every VLAN of the bridge; only the VLAN-scoped
// peers/addressing and knobs differ per target.
func resolveBridgeTarget(ctx context.Context, s microTypes.State, bridge string, vlan int, peersRaw string, anchor bridgeAnchor) (bridgeTarget, error) {
	target := bridgeTarget{Bridge: bridge, Vlan: vlan}
	target.Router = anchor.Router
	target.RouterPort = anchor.RouterPort
	target.FabricMAC = anchor.FabricMAC
	target.PortName = anchor.PortName

	peersRaw = strings.TrimSpace(peersRaw)
	if peersRaw == bridgePeersDiscover {
		// Unnumbered: BIRD discovers the ToR's link-local from RAs. No peers are
		// declared, and no local IPv4 is read (the bridge may carry one for
		// other reasons, but the BGP session is unnumbered).
		target.Discover = true
	} else {
		// The discover sentinel is an exclusive marker: it must not be combined
		// with a declared peer.
		for _, c := range strings.Split(peersRaw, ",") {
			if strings.TrimSpace(c) == bridgePeersDiscover {
				return target, fmt.Errorf("bridge %s combines the %q sentinel with declared peers", bridge, bridgePeersDiscover)
			}
		}
		peers, err := types.ParsePeers(peersRaw)
		if err != nil {
			return target, fmt.Errorf("bridge %s has invalid %s: %w", bridge, BgpPeersKey, err)
		}
		if len(peers) == 0 {
			return target, fmt.Errorf("bridge %s has no %s peers", bridge, BgpPeersKey)
		}
		target.Peers = peers
	}

	// Read the per-VLAN knob overrides (numbered or discover). router-id is
	// deliberately chassis-global and not overridable per-VLAN.
	if target.Vlan != 0 {
		if err := resolveBridgeVlanKnobs(ctx, s, bridge, target.Vlan, &target); err != nil {
			return target, err
		}
	}

	// Numbered: read the local transit IPv4 from the session interface
	// (bridge or <bridge>.<vlan>). Discover leaves LocalIP zero (unnumbered).
	if hasIPv4Peer(target.Peers) {
		local, err := bridgeIPv4(ctx, bridgeSessionInterface(target))
		if err != nil {
			return target, err
		}
		target.LocalIP = local
	}

	return target, nil
}

// resolveBridgeVlanKnobs reads the per-VLAN ASN/import-filter/advertise-table
// overrides from the bridge's external_ids.
func resolveBridgeVlanKnobs(ctx context.Context, s microTypes.State, bridge string, vlan int, target *bridgeTarget) error {
	suffix := "." + strconv.Itoa(vlan)

	if raw, err := VsctlGetIfExists(ctx, s, "bridge", bridge, "external-ids", attachAsnKey+suffix); err != nil {
		return err
	} else if raw = strings.TrimSpace(raw); raw != "" {
		n, err := strconv.ParseUint(raw, 10, 32)
		if err != nil || n == 0 {
			return fmt.Errorf("bridge %s has invalid %s%s: %q", bridge, attachAsnKey, suffix, raw)
		}
		target.LocalASN = uint32(n)
	}

	if raw, err := VsctlGetIfExists(ctx, s, "bridge", bridge, "external-ids", attachAdvertiseKey+suffix); err != nil {
		return err
	} else if raw = strings.TrimSpace(raw); raw != "" {
		n, err := strconv.ParseUint(raw, 10, 32)
		if err != nil {
			return fmt.Errorf("bridge %s has invalid %s%s: %q", bridge, attachAdvertiseKey, suffix, raw)
		}
		target.AdvertiseTable = uint32(n)
	}

	if raw, err := VsctlGetIfExists(ctx, s, "bridge", bridge, "external-ids", attachImportKey+suffix); err != nil {
		return err
	} else if raw = strings.TrimSpace(raw); raw != "" {
		imp, err := parseImportPolicy(raw)
		if err != nil {
			return fmt.Errorf("bridge %s has invalid %s%s: %w", bridge, attachImportKey, suffix, err)
		}
		target.ImportPolicy = imp
		target.ImportSet = true
	}

	return nil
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
// and distinct from the local address. Discover (unnumbered) carries no
// declared peers and no local IPv4; it is valid only in exactly that shape.
func validateBridgeAddressing(peers []types.Peer, discover bool, localIP netip.Addr, localASN uint32) error {
	if discover {
		if len(peers) > 0 {
			return fmt.Errorf("discover must not be combined with declared peers")
		}
		if localIP.IsValid() {
			return fmt.Errorf("discover is unnumbered; the bridge must not carry a transit IPv4")
		}
		return nil
	}

	if len(peers) == 0 {
		return fmt.Errorf("no %s peers", BgpPeersKey)
	}
	for _, p := range peers {
		if p.ASN == 0 || p.ASN == localASN {
			return fmt.Errorf("invalid peer ASN %d", p.ASN)
		}
	}

	if !localIP.IsValid() {
		return fmt.Errorf("numbered bridge-peering requires a local transit IPv4; use the %q sentinel for unnumbered", bridgePeersDiscover)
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
// bridge-peering targets (bridge-peering keeps the single-VRF-per-chassis model,
// unlike attach's per-provider tables). A router with an owner-set vrf-id (or an
// already-enabled dynamic-routing tunnel_key) pins the value; otherwise microovn
// defaults to the Neutron chassis-router convention (10).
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
	iface := bridgeSessionInterface(target)

	if target.Discover {
		// Unnumbered: the local plumbing is the link being up with accept_ra=0
		// (so the kernel never installs an RA-derived default).
		if acceptRa, err := ifaceAcceptRa(iface); err != nil || strings.TrimSpace(acceptRa) != "0" {
			return false
		}
	} else {
		want := target.LocalIP.String() + "/32"
		cidrs, err := ifaceIPv4CIDRs(ctx, iface)
		if err != nil || !stringSliceContains(cidrs, want) {
			return false
		}

		for _, p := range target.Peers {
			present, err := ifaceOnlinkRoutePresent(ctx, iface, p.Address, 0)
			if err != nil || !present {
				return false
			}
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
	if !target.Discover {
		if err := ownBridgePeers(ctx, s, target.Bridge, target.Peers); err != nil {
			return err
		}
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
	iface := bridgeSessionInterface(target)

	if _, err := shared.RunCommand(ctx, "ip", "link", "set", "dev", iface, "up"); err != nil {
		return fmt.Errorf("failed to bring up %s: %w", iface, err)
	}

	if target.Discover {
		// stop the kernel installing an RA-derived default route on the session
		// interface; BIRD's router discovery reads RAs off the raw socket and
		// does not need (or want) the kernel to act on them.
		if err := setIfaceAcceptRa(ctx, iface); err != nil {
			return err
		}
		return nil
	}

	want := target.LocalIP.String() + "/32"
	cidrs, err := ifaceIPv4CIDRs(ctx, iface)
	if err != nil {
		return err
	}
	if !stringSliceContains(cidrs, want) {
		if _, err := shared.RunCommand(ctx, "ip", "addr", "add", want, "dev", iface); err != nil {
			return fmt.Errorf("failed to add %s to %s: %w", want, iface, err)
		}
	}

	for _, p := range target.Peers {
		if _, err := shared.RunCommand(ctx, "ip", "route", "replace", p.Address+"/32", "dev", iface); err != nil {
			return fmt.Errorf("failed to add on-link route to peer %s on %s: %w", p.Address, iface, err)
		}
	}
	return nil
}

// ifaceAcceptRa reads the accept_ra sysctl for iface. It is read from procfs (not
// sysctl) so an interface name containing dots (a VLAN subinterface) is treated
// as a literal path component rather than a sysctl key separator.
func ifaceAcceptRa(iface string) (string, error) {
	data, err := os.ReadFile(filepath.Join("/proc/sys/net/ipv6/conf", iface, "accept_ra"))
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// setIfaceAcceptRa disables the kernel's RA processing on iface, so an
// RA-derived default route is never installed on the bridge-peering link.
func setIfaceAcceptRa(ctx context.Context, iface string) error {
	path := filepath.Join("/proc/sys/net/ipv6/conf", iface, "accept_ra")
	if err := os.WriteFile(path, []byte("0"), 0o644); err != nil {
		return fmt.Errorf("failed to set accept_ra=0 on %s: %w", iface, err)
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

// bridgeExportFilter renders the BGP export filter body shared by the numbered
// and discover bridge-peering renders: it advertises only the owner-produced /32
// advertisement routes (preserving their kernel metric as MED), read from the
// named advertisements kernel protocol, to the peer.
func bridgeExportFilter(advProto string) string {
	return fmt.Sprintf(`   if proto = %q && net.len = 32 && defined(krt_metric) then {
    bgp_med = krt_metric;
    accept;
   }
   reject;`, advProto)
}

// bridgeAdvertiseProto returns the name of the advertisements kernel protocol a
// bridge target's export filter reads from: the shared "advertisements" name,
// or a per-VLAN "advertisements_<vlan>" when the target overrides the
// advertise table.
func bridgeAdvertiseProto(target bridgeTarget, advertise uint32) string {
	if target.AdvertiseTable != 0 && target.AdvertiseTable != advertise {
		return fmt.Sprintf("advertisements_%d", target.Vlan)
	}
	return "advertisements"
}

// bridgeBgpBlock renders one numbered bridge-peering BGP session. It mirrors the
// attach numbered block but runs in the main namespace (no `vrf` directive) and
// pins the peer with `interface` + `onlink yes` because the local is a /32
// point-to-point address with no shared subnet.
func bridgeBgpBlock(i, j int, localASN uint32, importLine, advProto string, target bridgeTarget, p types.Peer) string {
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
%s
  };
 };
 bfd { passive yes; };
}
`, i, j, bridgeSessionInterface(target), localASN, target.LocalIP, p.Address, p.ASN, importLine, bridgeExportFilter(advProto))
}

// bridgeSessionInterface returns the Linux interface a bridge target runs BIRD
// on: the bridge itself (Vlan 0) or its <bridge>.<vlan> subinterface.
func bridgeSessionInterface(target bridgeTarget) string {
	if target.Vlan == 0 {
		return target.Bridge
	}
	return fmt.Sprintf("%s.%d", target.Bridge, target.Vlan)
}

// bridgeDiscoverPeersTable returns the BIRD neighbour-table name a discover
// target publishes/discovery peers in: the shared "peers" table for the
// un-suffixed form, or a per-VLAN "peers_<vlan>" table.
func bridgeDiscoverPeersTable(target bridgeTarget) string {
	if target.Vlan == 0 {
		return "peers"
	}
	return fmt.Sprintf("peers_%d", target.Vlan)
}

// bridgeDiscoverRadv renders one radv protocol that does router discovery on a
// discover target's session interface (learning the ToR's link-local from its
// Router Advertisements) and publishes the discovered peers into the target's
// neighbour table. Its protocol name is distinct from the feeding BGP protocol's
// (bridge_%d_discover) — two protocols cannot share a name, which BIRD rejects.
func bridgeDiscoverRadv(i int, target bridgeTarget) string {
	return fmt.Sprintf(`protocol radv bridge_%d_discover_radv {
 interface %q {
  router discovery yes;
  max ra interval 4;
  min ra interval 3;
 };
 neighbors { table %s; export all; };
}
`, i, bridgeSessionInterface(target), bridgeDiscoverPeersTable(target))
}

// bridgeDiscoverBgp renders one unnumbered IPv6 eBGP session for a discover
// target. It is keyed off the radv-discovered peers in the target's neighbour
// table and carries IPv4 NLRI via RFC 8950 extended next hop, rewriting the
// next hop to the session-source link-local (next hop self ebgp) so a ToR sees
// the session-source link-local as the IPv4 next hop.
func bridgeDiscoverBgp(i int, localASN uint32, importLine, advProto string, target bridgeTarget) string {
	return fmt.Sprintf(`protocol bgp bridge_%d_discover {
 interface %q;
 local as %d;
 neighbor range fe80::/10 external;
 dynamic name "bridge_%d_discover_";
 neighbors { table %s; };
 direct;
 ipv4 {
  next hop self ebgp;
  extended next hop on;
  require extended next hop on;
  %s
  export filter {
%s
  };
 };
 bfd on;
}
`, i, bridgeSessionInterface(target), localASN, i, bridgeDiscoverPeersTable(target), importLine, bridgeExportFilter(advProto))
}

// bridgeDiscoverNeighborTables renders the `neighbor table` declarations for
// every distinct discover neighbour table (the shared "peers" table is emitted
// once; each VLAN gets its own peers_<vlan> table).
func bridgeDiscoverNeighborTables(targets []bridgeTarget) string {
	seen := map[string]bool{}
	var b strings.Builder
	for _, t := range targets {
		if !t.Discover {
			continue
		}
		table := bridgeDiscoverPeersTable(t)
		if seen[table] {
			continue
		}
		seen[table] = true
		fmt.Fprintf(&b, "neighbor table %s;\n", table)
	}
	return b.String()
}

// bridgeOverrideAdvertisements renders one advertisements kernel protocol per
// per-VLAN advertise-table override (target.AdvertiseTable != 0 and != the
// chassis advertise table). Each reads the /32 advertisement routes its BGP
// sessions advertise; the advertise==learn collapse does not apply to an
// override table, so it exports nothing.
func bridgeOverrideAdvertisements(targets []bridgeTarget, advertise uint32) string {
	seen := map[uint32]bool{}
	var b strings.Builder
	for _, t := range targets {
		if t.AdvertiseTable == 0 || t.AdvertiseTable == advertise || seen[t.AdvertiseTable] {
			continue
		}
		seen[t.AdvertiseTable] = true
		fmt.Fprintf(&b, `protocol kernel %s {
 kernel table %d;
 learn;
 ipv4 { import filter { if net.len = 32 then accept; reject; }; export none; };
}
`, bridgeAdvertiseProto(t, advertise), t.AdvertiseTable)
	}
	return b.String()
}

// bridgeDiscoverBfdInterfaces renders the software-BFD interface blocks for the
// discover session interfaces (300 ms x 3, so a slow ToR link-local discovery
// does not flap the session). Each interface is emitted once.
func bridgeDiscoverBfdInterfaces(targets []bridgeTarget) string {
	seen := map[string]bool{}
	var b strings.Builder
	for _, t := range targets {
		if !t.Discover {
			continue
		}
		iface := bridgeSessionInterface(t)
		if seen[iface] {
			continue
		}
		seen[iface] = true
		fmt.Fprintf(&b, " interface %q { min rx interval 300 ms; min tx interval 300 ms; multiplier 3; };\n", iface)
	}
	return b.String()
}

// bridgeBirdConfig renders the BIRD configuration for a standalone (bridge-only)
// bridge-peering node. The unified render composes it with attach when both are
// active.
func bridgeBirdConfig(cfg bridgeConfig) string {
	return renderBirdConfig(nil, &cfg)
}
