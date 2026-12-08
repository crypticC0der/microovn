package bgp

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"sort"
	"strconv"
	"strings"

	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/logger"
	microTypes "github.com/canonical/microcluster/v3/microcluster/types"

	ovnCmd "github.com/canonical/microovn/microovn/ovn/cmd"
)

// The interconnect stitches provider traffic into the per-chassis BGP router.
// For bridge-peering it is collapsed onto the operator bridge: each provider
// network registers the operator bridge under its provider physnet and per-VLAN
// steering flows divert VLAN-tagged provider traffic from the NIC into the
// provider localnet patch. For the legacy attach-only path a NIC-less
// "microovn-ic" bridge still carries the two cookie-scoped localnet-to-localnet
// forwarding rules; the logical localnets (and their patch ports) are created by
// the topology owner's ovn-controller from the ovn-bridge-mappings entries.
const (
	// interconnectBridgeName is the MicroOVN-owned, NIC-less OVS bridge that
	// carries the provider<->interconnect forwarding. Its name (not an
	// external-id tag) is the ownership marker: the owner never uses this name.
	// It must stay within IFNAMSIZ (15 chars): a longer name makes `add-br`
	// leave a datapath-less zombie bridge.
	interconnectBridgeName = "microovn-ic"

	// interconnectFlowCookie scopes the OpenFlow rules MicroOVN installs on the
	// interconnect bridge (and the operator bridge-peering bridge), so teardown
	// removes only our own flows. Cookies are scoped per-bridge, so the same
	// value is safe on both.
	interconnectFlowCookie = "0x6d6963726f706f63"

	// steerFlowPriority is the OpenFlow priority MicroOVN uses on the operator
	// bridge. It sits above the normal L2 pipeline (so NIC traffic is diverted
	// into the fabric localnet patch) but below any higher-priority OVN rules.
	steerFlowPriority = 900

	// steerExceptionPriority is the OpenFlow priority of the local-delivery
	// exceptions installed above the blanket steer. It must outrank
	// steerFlowPriority so traffic addressed to the bridge's own transit IPv4
	// (and link-local IPv6) is delivered locally instead of being diverted to
	// the fabric localnet patch.
	steerExceptionPriority = 1000

	// steerProviderPriority is the OpenFlow priority of the per-VLAN provider
	// steering. It sits above the blanket fabric steer (steerFlowPriority) so
	// VLAN-tagged provider frames divert to their provider patch, and below the
	// local-delivery exceptions.
	steerProviderPriority = 950
)

// The interconnect resolver's only topology marker. Everything else is followed
// through OVN graph structure (type=router -> options:router-port, the second
// localnet on the provider physnet), so a third CMS that sets this one marker
// gets the same behaviour with no MicroOVN code change.
const (
	// bgpProviderSwitchExtKey is the external_ids key the topology owner stamps
	// on the flat provider switch (the fabric entry point). It is deliberately
	// owner-neutral — not Neutron's "neutron:provnet-network-type" — so any CMS
	// that manages a BGP interconnect topology can set it, with the value below.
	bgpProviderSwitchExtKey = "microovn-bgp-provider"
	bgpProviderSwitchValue  = "true"

	// localnetPortKey is the external_ids key ovn-controller stamps on a localnet
	// patch Port (the logical LSP name). It identifies the provider patch among
	// the two patches on the interconnect bridge.
	localnetPortKey = "ovn-localnet-port"
)

// providerMappingsJournalPrefix is the Open_vSwitch external-id key prefix
// (suffixed by the bridge name) that journals the provider physnets microovn
// registered an operator bridge under (one per provider VLAN). Teardown reads it
// back to remove exactly those entries, never the operator's fabric entry.
const providerMappingsJournalPrefix = "microovn-bgp-provider-mappings."

// interconnectFacts is the small, owner-neutral set of facts the interconnect
// engine needs. The resolver produces it from the provider marker + OVN graph
// structure, so no owner-specific naming is involved.
type interconnectFacts struct {
	// Providers is one entry per provider network (one per provider VLAN). Each
	// carries the VLAN it belongs to, its provider physnet, its localnet LSP
	// and its ingress (main) router MAC.
	Providers []interconnectProvider
}

// interconnectProvider is a single provider network on the interconnect
// topology: a provider VLAN with its physnet, its localnet LSP and the ingress
// (main) router's interconnect-port MAC (the destination MAC the steering
// rewrites the provider frame's destination to).
type interconnectProvider struct {
	// Vlan is the provider VLAN, read from the localnet LSP's tag (0 for an
	// untagged/flat provider).
	Vlan int
	// ProviderPhysnet is the provider localnet's options:network_name, used as
	// the physnet key in ovn-bridge-mappings.
	ProviderPhysnet string
	// ProviderLocalnetLSP is the localnet LSP name the provider patch carries
	// in its Port's external_ids:ovn-localnet-port.
	ProviderLocalnetLSP string
	// IngressMAC is the ingress (main) router's interconnect-port MAC, which the
	// provider->interconnect steering rewrites the destination to. Empty until
	// the router port is resolvable (treated as not-ready for flows).
	IngressMAC string
}

// interconnectResolver resolves the facts the interconnect engine needs. It is
// the seam that isolates the owner's entry point (the microovn-bgp-provider
// marker) from the engine, so a different owner convention can drop in without
// touching the engine.
type interconnectResolver interface {
	// Resolve returns the facts for this owner, or present=false (with no error)
	// when the owner's topology is absent on the node, so the engine can skip it.
	Resolve(ctx context.Context, s microTypes.State) (interconnectFacts, bool, error)
}

// interconnectResolvers are tried in order until one reports the topology is
// present. A node runs a single topology owner in practice, so the first match
// wins. The resolver is owner-neutral (it reads the microovn-bgp-provider marker
// and follows OVN graph structure), so a node whose owner hasn't set that marker
// resolves "absent" and the reconciler tears the (absent) bridge down each tick.
var interconnectResolvers = []interconnectResolver{
	interconnect{},
}

func resolveInterconnect(ctx context.Context, s microTypes.State) (interconnectFacts, bool, error) {
	for _, r := range interconnectResolvers {
		facts, present, err := r.Resolve(ctx, s)
		if err != nil {
			return interconnectFacts{}, false, err
		}
		if present {
			return facts, true, nil
		}
	}
	return interconnectFacts{}, false, nil
}

// interconnect resolves the interconnect from the owner's neutral provider
// marker plus OVN graph structure. There is no owner-specific naming anywhere in
// this resolver: the provider switch is the one tagged
// microovn-bgp-provider, and the interconnect switch / rewrite-MAC LRP are
// followed through the type=router -> options:router-port graph and the second
// localnet on the provider physnet.
type interconnect struct{}

func (interconnect) Resolve(ctx context.Context, s microTypes.State) (interconnectFacts, bool, error) {
	var facts interconnectFacts

	out, err := ovnCmd.NBCtlCluster(ctx, s, ovnCmd.DefaultDBStateWait, "--bare", "--columns=name",
		"find", "Logical_Switch", providerSwitchFindCond())
	if err != nil {
		return facts, false, err
	}
	switches := parseOvnFind(out)
	if len(switches) == 0 {
		// No provider switch carries the marker: not a BGP interconnect topology
		// (or it has not been created yet). Either way there is nothing to
		// interconnect.
		return facts, false, nil
	}

	// A node may run several provider networks (per-VLAN) and, in the general
	// case, several provider switches. Each provider localnet LSP is one
	// provider network: its options:network_name is the physnet, its tag is the
	// provider VLAN, and the main router's interconnect-port MAC carries the
	// ingress rewrite. All are read by attribute, never derived from names.
	for _, providerSwitch := range switches {
		localnets, err := resolveSwitchLspsOfType(ctx, s, providerSwitch, "localnet")
		if err != nil {
			return facts, false, fmt.Errorf("resolving provider localnet ports on provider switch %q: %w", providerSwitch, err)
		}
		for _, lsp := range localnets {
			provider, err := resolveInterconnectProvider(ctx, s, lsp)
			if err != nil {
				return facts, false, err
			}
			facts.Providers = append(facts.Providers, provider)
		}
	}

	sort.Slice(facts.Providers, func(i, j int) bool { return facts.Providers[i].Vlan < facts.Providers[j].Vlan })
	return facts, true, nil
}

// resolveInterconnectProvider resolves one provider localnet LSP into its
// provider fact: VLAN (tag), physnet (network_name) and ingress MAC.
func resolveInterconnectProvider(ctx context.Context, s microTypes.State, localnetLSP string) (interconnectProvider, error) {
	var provider interconnectProvider
	provider.ProviderLocalnetLSP = localnetLSP

	vlan, err := lspLocalnetVlan(ctx, s, localnetLSP)
	if err != nil {
		return provider, err
	}
	provider.Vlan = vlan

	physnet, err := nbGetIfExists(ctx, s, "Logical_Switch_Port", localnetLSP, "options:network_name")
	if err != nil {
		return provider, err
	}
	provider.ProviderPhysnet = strings.TrimSpace(physnet)

	// The main router's interconnect-port MAC is the destination MAC the
	// steering rewrites to. Empty until the LRP exists (treated as not-ready,
	// never a hard failure).
	ingressLRP, err := resolveInterconnectLrp(ctx, s, localnetLSP, provider.ProviderPhysnet)
	if err != nil {
		return provider, err
	}
	mac, err := nbGetIfExists(ctx, s, "Logical_Router_Port", ingressLRP, "mac")
	if err != nil {
		return provider, err
	}
	provider.IngressMAC = strings.ToLower(strings.TrimSpace(mac))

	return provider, nil
}

// lspLocalnetVlan returns the VLAN a localnet LSP belongs to, read from its tag
// column (OVN renders a single-element or empty set). Zero means an untagged
// (flat) provider.
func lspLocalnetVlan(ctx context.Context, s microTypes.State, lsp string) (int, error) {
	raw, err := nbGetIfExists(ctx, s, "Logical_Switch_Port", lsp, "tag")
	if err != nil {
		return 0, err
	}
	raw = strings.Trim(strings.TrimSpace(raw), "[]")
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	vlan, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("localnet LSP %s has non-integer tag %q", lsp, raw)
	}
	return vlan, nil
}

// providerSwitchFindCond returns the ovn-nbctl find condition that selects the
// provider switch: the switch the topology owner tagged with the neutral
// microovn-bgp-provider marker.
func providerSwitchFindCond() string {
	return "external_ids:" + bgpProviderSwitchExtKey + "=" + bgpProviderSwitchValue
}

// switchLspOfTypeArgs returns the ovn-nbctl find arguments that enumerate every
// LSP of the given type in the NB. The switch<->port association lives only in
// Logical_Switch.ports (Logical_Switch_Port has no logical_switch column to
// search by), so a switch's single LSP of a type is selected from this
// enumeration by a ports{>=}<uuid> membership check (see resolveSwitchLspOfType).
func switchLspOfTypeArgs(typ string) []string {
	return []string{"find", "Logical_Switch_Port", "type=" + typ}
}

// portsContainsCond renders the ports{>=}<uuid> set-membership condition that
// matches only switches (or routers) whose ports set contains the given
// LSP/LRP uuid (the same unquoted "ports{>=}<uuid>" idiom resolveAttachTarget
// and resolveTargetRouter use).
func portsContainsCond(uuid string) string {
	return "ports{>=}" + uuid
}

// resolveSwitchLspOfType finds a switch's single LSP of the given type by
// enumerating every LSP of that type and keeping the one the switch's ports set
// contains. Exactly one is required.
func resolveSwitchLspOfType(ctx context.Context, s microTypes.State, sw, typ string) (string, error) {
	lsps, err := resolveSwitchLspsOfType(ctx, s, sw, typ)
	if err != nil {
		return "", err
	}
	return singleFindName(strings.Join(lsps, "\n"))
}

// resolveSwitchLspsOfType finds every LSP of the given type on a switch by
// enumerating every LSP of that type and keeping those the switch's ports set
// contains (the switch's localnet LSPs — one per provider VLAN).
func resolveSwitchLspsOfType(ctx context.Context, s microTypes.State, sw, typ string) ([]string, error) {
	enumArgs := append([]string{"--bare", "--columns=_uuid,name"}, switchLspOfTypeArgs(typ)...)
	lspOut, err := ovnCmd.NBCtlCluster(ctx, s, ovnCmd.DefaultDBStateWait, enumArgs...)
	if err != nil {
		return nil, err
	}

	var candidates []string
	for _, pair := range parseOvnFindPairs(lspOut) {
		lspUUID, lspName := pair[0], pair[1]

		memberOut, err := ovnCmd.NBCtlCluster(ctx, s, ovnCmd.DefaultDBStateWait,
			"--bare", "--columns=name",
			"find", "Logical_Switch",
			"name="+sw,
			portsContainsCond(lspUUID),
		)
		if err != nil {
			return nil, err
		}
		if len(parseOvnFind(memberOut)) == 1 {
			candidates = append(candidates, lspName)
		}
	}

	return candidates, nil
}

// switchForPort resolves the switch whose ports set contains the given LSP uuid.
func switchForPort(ctx context.Context, s microTypes.State, lspUUID string) (string, error) {
	out, err := ovnCmd.NBCtlCluster(ctx, s, ovnCmd.DefaultDBStateWait,
		"--bare", "--columns=name",
		"find", "Logical_Switch",
		portsContainsCond(lspUUID),
	)
	if err != nil {
		return "", err
	}
	return singleFindName(out)
}

// physnetLocalnetArgs returns the ovn-nbctl find arguments that enumerate every
// type=localnet LSP on a given physnet.
func physnetLocalnetArgs(physnet string) []string {
	return []string{"find", "Logical_Switch_Port", "type=localnet", "options:network_name=" + physnet}
}

// resolveInterconnectLrp finds the main BGP router's interconnect LRP — the one
// whose peer switch is the interconnect switch — by graph structure, with no
// owner-derived name. The interconnect switch is the switch, other than the
// provider switch, whose localnet lives on the provider physnet: enumerate that
// physnet's localnet LSPs, drop the provider's own, and the one that remains
// belongs to the interconnect switch, whose single type=router LSP leads
// (options:router-port) to the interconnect LRP. Exactly one provider + one
// interconnect localnet on the physnet is required.
func resolveInterconnectLrp(ctx context.Context, s microTypes.State, providerLocalnetLSP, physnet string) (string, error) {
	enumArgs := append([]string{"--bare", "--columns=_uuid,name"}, physnetLocalnetArgs(physnet)...)
	lspOut, err := ovnCmd.NBCtlCluster(ctx, s, ovnCmd.DefaultDBStateWait, enumArgs...)
	if err != nil {
		return "", err
	}

	var icLspUUID, icLspName string
	for _, pair := range parseOvnFindPairs(lspOut) {
		uuid, name := pair[0], pair[1]
		if name == providerLocalnetLSP {
			continue
		}
		if icLspUUID != "" {
			return "", fmt.Errorf("multiple non-provider localnets on physnet %q (%q and %q); a single provider + interconnect is required", physnet, icLspName, name)
		}
		icLspUUID, icLspName = uuid, name
	}
	if icLspUUID == "" {
		return "", fmt.Errorf("no interconnect localnet on provider physnet %q", physnet)
	}

	icSwitch, err := switchForPort(ctx, s, icLspUUID)
	if err != nil {
		return "", fmt.Errorf("resolving the interconnect switch for physnet %q: %w", physnet, err)
	}

	routerLsp, err := resolveSwitchLspOfType(ctx, s, icSwitch, "router")
	if err != nil {
		return "", fmt.Errorf("resolving the interconnect switch %q router LSP: %w", icSwitch, err)
	}

	lrp, err := nbGetIfExists(ctx, s, "Logical_Switch_Port", routerLsp, "options:router-port")
	if err != nil {
		return "", err
	}
	lrp = strings.TrimSpace(lrp)
	if lrp == "" {
		return "", fmt.Errorf("interconnect switch %q router LSP %q has no options:router-port", icSwitch, routerLsp)
	}
	return lrp, nil
}

// parseOvnFindPairs flattens a --bare --columns=a,b ovn-nbctl find result into
// the [value1, value2, value1, value2, ...] field sequence and returns it as
// ordered pairs [ [a1,b1], [a2,b2], ... ]. ovn-nbctl emits one column per line
// with a blank line between records, so the flattened fields (whitespace-split)
// are exactly the interleaved column values and must be walked two at a time —
// never per line.
func parseOvnFindPairs(stdout string) [][2]string {
	fields := strings.Fields(stdout)
	pairs := make([][2]string, 0, len(fields)/2)
	for i := 0; i+1 < len(fields); i += 2 {
		pairs = append(pairs, [2]string{fields[i], fields[i+1]})
	}
	return pairs
}

// singleFindName interprets a --bare --columns=name ovn-nbctl find result that
// must contain exactly one row and returns that row.
func singleFindName(stdout string) (string, error) {
	rows := parseOvnFind(stdout)
	if len(rows) != 1 {
		return "", fmt.Errorf("expected exactly one result, found %v", rows)
	}
	return rows[0], nil
}

// steerBridge is a per-VLAN bridge-peering target whose NIC traffic must be
// steered from the operator bridge into OVN. Two steering paths are installed:
// the blanket fabric steer (FIP ingress, rewritten to the fabric LRP MAC) and a
// per-VLAN provider steer (VLAN-tagged provider traffic, stripped + rewritten
// to the provider ingress MAC). IPv4 is the bridge's own transit address
// (numbered /32; zero for discover), used for the local-delivery exceptions
// that prevent the blanket steer from diverting the bridge's own traffic
// (including its BGP session). FabricLRPMAC is the anchor LRP's MAC, and
// FabricPhysnet the physnet the fabric localnet is on (read from
// ovn-bridge-mappings); ProviderPhysnet is the per-VLAN provider physnet the
// provider localnet patch is on.
type steerBridge struct {
	Name            string
	Vlan            int
	IPv4            netip.Addr
	FabricLRPMAC    string
	FabricPhysnet   string
	ProviderPhysnet string
}

// reconcileInterconnect brings the interconnect datapath in line with the
// resolved owner topology. With bridge-peering active (bridges non-empty) the
// provider networks are collapsed onto the operator bridge: no NIC-less
// interconnect bridge is created, each provider VLAN registers the operator
// bridge under its provider physnet, and per-VLAN steering flows are installed.
// With only attach active (bridges empty) the legacy NIC-less interconnect
// bridge is preserved unchanged (the attach path is out of scope). It tears
// down when the topology is absent.
func reconcileInterconnect(ctx context.Context, s microTypes.State, bridges []steerBridge) error {
	facts, present, err := resolveInterconnect(ctx, s)
	if err != nil {
		return err
	}
	if !present || len(facts.Providers) == 0 {
		return teardownInterconnect(ctx, s)
	}

	// Resolve each active bridge's fabric physnet from the current
	// ovn-bridge-mappings. The operator registers br-bgp under the fabric physnet
	// (e.g. extnet:br-bgp); that entry is what makes ovn-controller create the
	// fabric localnet patch on br-bgp, so a missing entry means the fabric patch
	// cannot exist and steering simply waits for the next tick.
	for i := range bridges {
		physnet, err := bridgeFabricPhysnet(ctx, s, bridges[i].Name)
		if err != nil {
			return err
		}
		bridges[i].FabricPhysnet = physnet
		bridges[i].ProviderPhysnet = providerPhysnetForVlan(facts, bridges[i].Vlan)
	}

	if len(bridges) == 0 {
		// Attach-only: legacy NIC-less interconnect bridge (unchanged).
		if err := ensureInterconnect(ctx, s, facts.Providers[0].ProviderPhysnet, nil); err != nil {
			return err
		}
		return reconcileInterconnectFlows(ctx, s, facts.Providers[0])
	}

	if err := setCollapsedBridgeMappings(ctx, s, bridges); err != nil {
		return err
	}
	return reconcileCollapsedFlows(ctx, s, facts, bridges)
}

// providerPhysnetForVlan returns the provider physnet for a bridge-peering VLAN
// (matched by the provider localnet LSP's tag), falling back to the first
// provider for the back-compat un-suffixed form.
func providerPhysnetForVlan(facts interconnectFacts, vlan int) string {
	for _, p := range facts.Providers {
		if p.Vlan == vlan {
			return p.ProviderPhysnet
		}
	}
	if vlan == 0 && len(facts.Providers) > 0 {
		return facts.Providers[0].ProviderPhysnet
	}
	return ""
}

// ensureInterconnect creates the NIC-less interconnect bridge and registers it in
// ovn-bridge-mappings under the provider physnet (so ovn-controller patches the
// two provider-physnet localnets onto it), while registering each active
// bridge-peering bridge under its fabric physnet (so ovn-controller patches its
// fabric localnet port onto it). Idempotent.
func ensureInterconnect(ctx context.Context, s microTypes.State, providerPhysnet string, bridges []steerBridge) error {
	if _, err := ovnCmd.VSCtl(ctx, s, "--may-exist", "add-br", interconnectBridgeName); err != nil {
		return fmt.Errorf("failed to create interconnect bridge %s: %w", interconnectBridgeName, err)
	}
	return setBridgeMappings(ctx, s, providerPhysnet, bridges)
}

// bridgeFabricPhysnet returns the physnet the given operator bridge is registered
// under in ovn-bridge-mappings (the fabric physnet). It reports not-present (false,
// no error) when the bridge is not mapped, which means ovn-controller has no
// fabric localnet patch for it yet.
func bridgeFabricPhysnet(ctx context.Context, s microTypes.State, bridge string) (string, error) {
	current, err := VsctlGetIfExists(ctx, s, "Open_vSwitch", ".", "external_ids", "ovn-bridge-mappings")
	if err != nil {
		return "", err
	}
	physnet, _ := mappingPhysnet(current, bridge)
	return strings.TrimSpace(physnet), nil
}

// interfaceOfport returns the OpenFlow port number of an OVS interface, reporting
// not-ready (false, no error) when OVS has not assigned a positive ofport yet.
func interfaceOfport(ctx context.Context, s microTypes.State, iface string) (int, bool, error) {
	raw, err := VsctlGetIfExists(ctx, s, "Interface", iface, "ofport", "")
	if err != nil {
		return 0, false, err
	}
	ofport, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || ofport <= 0 {
		return 0, false, nil
	}
	return ofport, true, nil
}

// bridgeSystemOfport resolves the single physical (type=system) port on the
// operator bridge — the NIC carrying the ToR↔FIP traffic steering diverts. It
// reports not-ready when the nic is absent or its ofport is not yet assigned.
// The bridge's own internal port and the fabric localnet patch are type
// internal/patch and are not considered.
func bridgeSystemOfport(ctx context.Context, s microTypes.State, bridge string) (int, bool, error) {
	out, err := ovnCmd.VSCtl(ctx, s, "list-ports", bridge)
	if err != nil {
		return 0, false, err
	}
	var system string
	for _, port := range strings.Fields(out) {
		ifaceType, err := VsctlGetIfExists(ctx, s, "Interface", port, "type", "")
		if err != nil {
			return 0, false, err
		}
		if t := strings.TrimSpace(ifaceType); t != "system" && t != "" {
			continue
		}
		if system != "" {
			return 0, false, fmt.Errorf("operator bridge %s has multiple physical ports (%s, %s); steering a single NIC is not supported", bridge, system, port)
		}
		system = port
	}
	if system == "" {
		return 0, false, nil
	}
	return interfaceOfport(ctx, s, system)
}

// setBridgeMappings recomputes ovn-bridge-mappings: it applies the provider
// physnet -> interconnect bridge entry (or removes it when the provider physnet
// is empty) and, for each active bridge-peering bridge, registers it under its
// fabric physnet. Every unrelated entry is preserved verbatim.
func setBridgeMappings(ctx context.Context, s microTypes.State, providerPhysnet string, bridges []steerBridge) error {
	current, err := VsctlGetIfExists(ctx, s, "Open_vSwitch", ".", "external_ids", "ovn-bridge-mappings")
	if err != nil {
		return err
	}

	updated := interconnectMapping(current, providerPhysnet)
	for _, bridge := range bridges {
		updated = bridgeMapping(updated, bridge.Name, bridge.FabricPhysnet)
	}

	if updated == current {
		return nil
	}
	if updated == "" {
		_, err = ovnCmd.VSCtl(ctx, s, "remove", "Open_vSwitch", ".", "external_ids", "ovn-bridge-mappings")
	} else {
		_, err = ovnCmd.VSCtl(ctx, s, "set", "Open_vSwitch", ".", "external_ids:ovn-bridge-mappings="+updated)
	}
	return err
}

// setCollapsedBridgeMappings reconciles ovn-bridge-mappings for the collapsed
// (bridge-peering) path: each operator bridge registers under its fabric physnet
// AND, when resolved, under its per-VLAN provider physnet — both additively, so
// one bridge may appear under several physnets at once. Stale provider entries
// (a provider VLAN that was removed) are dropped using the provider-mappings
// journal; the operator's fabric entry and every unrelated entry are preserved.
func setCollapsedBridgeMappings(ctx context.Context, s microTypes.State, bridges []steerBridge) error {
	current, err := VsctlGetIfExists(ctx, s, "Open_vSwitch", ".", "external_ids", "ovn-bridge-mappings")
	if err != nil {
		return err
	}

	updated := current
	for _, bridge := range bridges {
		prev := readProviderMappings(ctx, s, bridge.Name)
		prevSet := map[string]bool{}
		for _, p := range prev {
			prevSet[p] = true
		}
		// Drop any previously-journaled provider entry no longer targeted.
		for p := range prevSet {
			if p != bridge.ProviderPhysnet {
				updated = bridgeUnmapping(updated, bridge.Name, p)
			}
		}
		updated = bridgeMapping(updated, bridge.Name, bridge.FabricPhysnet)
		updated = bridgeMapping(updated, bridge.Name, bridge.ProviderPhysnet)
		writeProviderMappings(ctx, s, bridge.Name, bridge.ProviderPhysnet)
	}

	if updated == current {
		return nil
	}
	if updated == "" {
		_, err = ovnCmd.VSCtl(ctx, s, "remove", "Open_vSwitch", ".", "external_ids", "ovn-bridge-mappings")
	} else {
		_, err = ovnCmd.VSCtl(ctx, s, "set", "Open_vSwitch", ".", "external_ids:ovn-bridge-mappings="+updated)
	}
	return err
}

// readProviderMappings reads the journaled provider physnets for a bridge.
func readProviderMappings(ctx context.Context, s microTypes.State, bridge string) []string {
	raw, err := VsctlGetIfExists(ctx, s, "Open_vSwitch", ".", "external-ids", providerMappingsJournalPrefix+bridge)
	if err != nil {
		logger.Warnf("Failed to read journaled provider mappings for bridge %s: %v", bridge, err)
		return nil
	}
	var out []string
	for _, p := range strings.Split(raw, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// writeProviderMappings journals the provider physnet(s) microovn registered a
// bridge under, replacing any previous journal entry.
func writeProviderMappings(ctx context.Context, s microTypes.State, bridge, physnet string) {
	if physnet == "" {
		if _, err := ovnCmd.VSCtl(ctx, s, "remove", "Open_vSwitch", ".", "external_ids", providerMappingsJournalPrefix+bridge); err != nil {
			logger.Warnf("Failed to clear journaled provider mappings for bridge %s: %v", bridge, err)
		}
		return
	}
	if _, err := ovnCmd.VSCtl(ctx, s, "set", "Open_vSwitch", ".", "external_ids:"+providerMappingsJournalPrefix+bridge+"="+physnet); err != nil {
		logger.Warnf("Failed to journal provider mappings for bridge %s: %v", bridge, err)
	}
}

// removeCollapsedBridgeMappings removes the provider-physnet entries microovn
// registered (journaled per bridge) from ovn-bridge-mappings, leaving every
// fabric and unrelated entry intact. It must not rely on the owned-bridge
// journal: detach removes a bridge from that journal before teardown runs, but
// the provider-mappings journal is only cleared here, so it enumerates bridges
// and reads their journal directly.
func removeCollapsedBridgeMappings(ctx context.Context, s microTypes.State) error {
	current, err := VsctlGetIfExists(ctx, s, "Open_vSwitch", ".", "external_ids", "ovn-bridge-mappings")
	if err != nil {
		return err
	}

	out, err := ovnCmd.VSCtl(ctx, s, "--bare", "--columns", "name", "find", "bridge")
	if err != nil {
		return err
	}

	updated := current
	for _, bridge := range parseOvnFind(out) {
		physnets := readProviderMappings(ctx, s, bridge)
		if len(physnets) == 0 {
			continue
		}
		for _, p := range physnets {
			updated = bridgeUnmapping(updated, bridge, p)
		}
		writeProviderMappings(ctx, s, bridge, "")
	}

	if updated == current {
		return nil
	}
	if updated == "" {
		_, err = ovnCmd.VSCtl(ctx, s, "remove", "Open_vSwitch", ".", "external_ids", "ovn-bridge-mappings")
	} else {
		_, err = ovnCmd.VSCtl(ctx, s, "set", "Open_vSwitch", ".", "external_ids:ovn-bridge-mappings="+updated)
	}
	return err
}

// interconnectMapping computes the desired ovn-bridge-mappings value for the
// interconnect bridge entry: it drops any existing entry that maps to the
// interconnect bridge (handling a provider-physnet change) and, when physnet is
// non-empty, appends physnet:bridge. Unrelated entries are preserved verbatim.
func interconnectMapping(current, physnet string) string {
	var entries []string
	for _, entry := range strings.Split(current, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		_, bridge, ok := strings.Cut(entry, ":")
		if !ok {
			// Preserve whatever we cannot parse as physnet:bridge (e.g. a bare
			// bridge name) verbatim rather than dropping it.
			entries = append(entries, entry)
			continue
		}
		if bridge == interconnectBridgeName {
			continue
		}
		entries = append(entries, entry)
	}
	if physnet != "" {
		entries = append(entries, physnet+":"+interconnectBridgeName)
	}
	sort.Strings(entries)
	return strings.Join(entries, ",")
}

// bridgeMapping ensures the mapping carries "physnet:bridge" without disturbing
// any other entry, including a different physnet the same bridge is already
// registered under (a bridge may register under its fabric physnet and one
// provider physnet per VLAN simultaneously). An empty physnet leaves the
// mapping untouched.
func bridgeMapping(current, bridge, physnet string) string {
	if physnet == "" || mappingHas(current, physnet, bridge) {
		return current
	}
	entries := splitMapping(current)
	entries = append(entries, physnet+":"+bridge)
	sort.Strings(entries)
	return strings.Join(entries, ",")
}

// bridgeUnmapping removes exactly one "physnet:bridge" entry from a
// physnet:bridge mapping, preserving every other entry (including other
// physnets the same bridge is registered under).
func bridgeUnmapping(current, bridge, physnet string) string {
	if physnet == "" {
		return current
	}
	entries := splitMapping(current)
	out := entries[:0]
	for _, entry := range entries {
		p, b, ok := strings.Cut(entry, ":")
		if ok && p == physnet && b == bridge {
			continue
		}
		out = append(out, entry)
	}
	return strings.Join(out, ",")
}

// splitMapping returns the non-empty, trimmed entries of a physnet:bridge
// mapping string.
func splitMapping(current string) []string {
	var entries []string
	for _, entry := range strings.Split(current, ",") {
		entry = strings.TrimSpace(entry)
		if entry != "" {
			entries = append(entries, entry)
		}
	}
	return entries
}

// mappingHas reports whether a mapping string carries exactly "physnet:bridge".
func mappingHas(current, physnet, bridge string) bool {
	for _, entry := range splitMapping(current) {
		if entry == physnet+":"+bridge {
			return true
		}
	}
	return false
}

// mappingPhysnet returns the physnet the given bridge is registered under in a
// physnet:bridge mapping string, if any.
func mappingPhysnet(current, bridge string) (string, bool) {
	for _, entry := range splitMapping(current) {
		physnet, b, ok := strings.Cut(entry, ":")
		if !ok {
			continue
		}
		if b == bridge {
			return physnet, true
		}
	}
	return "", false
}

// reconcileInterconnectFlows installs the legacy (attach-only) NIC-less
// interconnect bridge's two localnet-to-localnet forwarding rules once the
// patches and the ingress MAC are ready; otherwise it waits for the next tick.
func reconcileInterconnectFlows(ctx context.Context, s microTypes.State, provider interconnectProvider) error {
	mac, ok := normalizeMAC(provider.IngressMAC)
	if !ok {
		logger.Debugf("Interconnect ingress MAC %q is not resolvable yet; waiting", provider.IngressMAC)
		return nil
	}

	prov, ic, ready, err := interconnectPatchOfports(ctx, s, provider.ProviderLocalnetLSP)
	if err != nil {
		return err
	}
	if !ready {
		logger.Debugf("Interconnect patch ports are not ready yet; waiting")
		return nil
	}

	return applyInterconnectFlows(ctx, interconnectFlows(prov, ic, mac))
}

// reconcileCollapsedFlows installs the collapsed (bridge-peering) steering flows
// on each operator bridge: the local-delivery exceptions, the blanket fabric
// steer and, for each per-VLAN provider target, the VLAN-tagged provider steer.
// A half-formed topology waits for the next tick rather than hard-failing.
func reconcileCollapsedFlows(ctx context.Context, s microTypes.State, facts interconnectFacts, bridges []steerBridge) error {
	for _, bridge := range bridges {
		fabricMAC, ok := normalizeMAC(bridge.FabricLRPMAC)
		if !ok {
			logger.Debugf("Bridge %s fabric LRP MAC %q is not resolvable yet; waiting", bridge.Name, bridge.FabricLRPMAC)
			continue
		}

		nic, ok, err := bridgeSystemOfport(ctx, s, bridge.Name)
		if err != nil {
			return err
		}
		if !ok {
			logger.Debugf("Operator bridge %s physical NIC ofport is not ready yet; waiting", bridge.Name)
			continue
		}

		patches, err := bridgePatchOfports(ctx, s, bridge.Name)
		if err != nil {
			return err
		}
		fabricPatch, ok := patches[bridge.FabricPhysnet]
		if !ok {
			logger.Debugf("Operator bridge %s fabric localnet patch (%s) ofport is not ready yet; waiting", bridge.Name, bridge.FabricPhysnet)
			continue
		}

		providerPatch := 0
		providerMAC := ""
		if p, ok := interconnectProviderForVlan(facts, bridge.Vlan); ok && bridge.Vlan != 0 {
			if m, ok := normalizeMAC(p.IngressMAC); !ok {
				logger.Debugf("Bridge %s provider ingress MAC %q is not resolvable yet; waiting", bridge.Name, p.IngressMAC)
				continue
			} else {
				providerMAC = m
			}
			providerPatch = patches[bridge.ProviderPhysnet]
		}

		flows := bridgeSteerFlows(nic, fabricPatch, providerPatch, bridge.IPv4, fabricMAC, providerMAC, bridge.Vlan)
		if err := applyBridgeSteerFlows(ctx, bridge.Name, flows); err != nil {
			return err
		}
	}

	return nil
}

// interconnectProviderForVlan returns the interconnect provider whose VLAN
// matches a bridge-peering target's VLAN, falling back to the first provider for
// the un-suffixed (back-compat) form.
func interconnectProviderForVlan(facts interconnectFacts, vlan int) (interconnectProvider, bool) {
	for _, p := range facts.Providers {
		if p.Vlan == vlan {
			return p, true
		}
	}
	if vlan == 0 && len(facts.Providers) > 0 {
		return facts.Providers[0], true
	}
	return interconnectProvider{}, false
}

// bridgePatchOfports resolves the type=patch ports on an operator bridge and maps
// each to the physnet its localnet patch belongs to (via the Patch Port's
// external_ids:ovn-localnet-port -> localnet LSP options:network_name). Patches
// without a positive ofport or a resolvable physnet are omitted, so a caller can
// tell "not ready yet" from an actual physnet match.
func bridgePatchOfports(ctx context.Context, s microTypes.State, bridge string) (map[string]int, error) {
	out, err := ovnCmd.VSCtl(ctx, s, "list-ports", bridge)
	if err != nil {
		return nil, err
	}

	patches := map[string]int{}
	for _, port := range strings.Fields(out) {
		ifaceType, err := VsctlGetIfExists(ctx, s, "Interface", port, "type", "")
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(ifaceType) != "patch" {
			continue
		}

		ofport, ok, err := interfaceOfport(ctx, s, port)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}

		lsp, err := VsctlGetIfExists(ctx, s, "Port", port, "external_ids", localnetPortKey)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(lsp) == "" {
			continue
		}
		physnet, err := nbGetIfExists(ctx, s, "Logical_Switch_Port", lsp, "options:network_name")
		if err != nil {
			return nil, err
		}
		if physnet = strings.TrimSpace(physnet); physnet == "" {
			continue
		}
		patches[physnet] = ofport
	}
	return patches, nil
}

// interconnectPatchOfports resolves the provider and interconnect localnet patch
// ofports on the interconnect bridge, and reports whether both are ready
// (type=patch with a positive ofport). The provider patch is the one whose Port
// carries the given localnet LSP in external_ids:ovn-localnet-port; the
// interconnect patch is the other localnet patch. The bridge carries exactly
// these two localnet patches — no steering patches.
func interconnectPatchOfports(ctx context.Context, s microTypes.State, providerLsp string) (provider, interconnect int, ready bool, err error) {
	out, err := ovnCmd.VSCtl(ctx, s, "list-ports", interconnectBridgeName)
	if err != nil {
		return 0, 0, false, err
	}

	for _, port := range strings.Fields(out) {
		ifaceType, err := VsctlGetIfExists(ctx, s, "Interface", port, "type", "")
		if err != nil {
			return 0, 0, false, err
		}
		if strings.TrimSpace(ifaceType) != "patch" {
			continue
		}

		ofportRaw, err := VsctlGetIfExists(ctx, s, "Interface", port, "ofport", "")
		if err != nil {
			return 0, 0, false, err
		}
		ofport, err := strconv.Atoi(strings.TrimSpace(ofportRaw))
		if err != nil || ofport <= 0 {
			// ovn-controller may not have assigned the ofport yet.
			continue
		}

		lsp, err := VsctlGetIfExists(ctx, s, "Port", port, "external_ids", localnetPortKey)
		if err != nil {
			return 0, 0, false, err
		}
		switch lsp {
		case providerLsp:
			if provider != 0 {
				return 0, 0, false, fmt.Errorf("multiple provider patches on interconnect bridge %s", interconnectBridgeName)
			}
			provider = ofport
		default:
			if interconnect != 0 {
				return 0, 0, false, fmt.Errorf("multiple interconnect patches on interconnect bridge %s", interconnectBridgeName)
			}
			interconnect = ofport
		}
	}

	if provider == 0 || interconnect == 0 {
		return 0, 0, false, nil
	}
	return provider, interconnect, true, nil
}

// interconnectFlows renders the two cookie-scoped forwarding rules: provider ->
// interconnect rewrites the destination MAC to the ingress router; interconnect
// -> provider forwards as-is.
func interconnectFlows(providerOfport, interconnectOfport int, ingressMAC string) []string {
	return []string{
		fmt.Sprintf("cookie=%s,priority=10,in_port=%d,actions=mod_dl_dst:%s,output:%d", interconnectFlowCookie, providerOfport, ingressMAC, interconnectOfport),
		fmt.Sprintf("cookie=%s,priority=10,in_port=%d,actions=output:%d", interconnectFlowCookie, interconnectOfport, providerOfport),
	}
}

// bridgeSteerFlows renders the operator bridge's cookie-scoped steering rules:
// local-delivery exceptions above the blanket steer, a per-VLAN provider steer
// (when vlan != 0), then the blanket fabric steer and its return path. The
// exceptions divert traffic addressed to the bridge's own IPv4 (its BGP transit
// address) and link-local IPv6 to the normal L2 pipeline rather than into a
// patch, so the bridge's own IP stack (and BGP session) keeps working. The
// per-VLAN provider steer diverts VLAN-tagged provider traffic from the NIC into
// the provider patch, stripping the tag and rewriting the destination to the
// provider ingress MAC (the OVN localnet LSP's tag adds the tag back on egress,
// so the return path is a plain output). The blanket fabric steer then diverts
// all other IPv4/IPv6 NIC traffic into the fabric patch, rewriting the frame's
// destination to the chassis fabric LRP's MAC (the FIP frame arrives with the
// bridge MAC, which OVN will not route otherwise), and everything that comes
// back from a patch is returned to the NIC.
func bridgeSteerFlows(nicOfport, fabricPatchOfport, providerPatchOfport int, bridgeIPv4 netip.Addr, fabricLRPMAC, providerLRPMAC string, vlan int) []string {
	flows := make([]string, 0, 7)
	if bridgeIPv4.IsValid() {
		flows = append(flows, fmt.Sprintf("cookie=%s,priority=%d,ip,in_port=%d,nw_dst=%s/32,actions=NORMAL", interconnectFlowCookie, steerExceptionPriority, nicOfport, bridgeIPv4))
	}
	flows = append(flows, fmt.Sprintf("cookie=%s,priority=%d,ipv6,in_port=%d,ipv6_dst=fe80::/10,actions=NORMAL", interconnectFlowCookie, steerExceptionPriority, nicOfport))

	if vlan != 0 && providerPatchOfport != 0 {
		flows = append(flows,
			fmt.Sprintf("cookie=%s,priority=%d,ip,dl_vlan=%d,in_port=%d,actions=strip_vlan,mod_dl_dst:%s,output:%d", interconnectFlowCookie, steerProviderPriority, vlan, nicOfport, providerLRPMAC, providerPatchOfport),
			fmt.Sprintf("cookie=%s,priority=%d,ipv6,dl_vlan=%d,in_port=%d,actions=strip_vlan,mod_dl_dst:%s,output:%d", interconnectFlowCookie, steerProviderPriority, vlan, nicOfport, providerLRPMAC, providerPatchOfport),
			fmt.Sprintf("cookie=%s,priority=%d,in_port=%d,actions=output:%d", interconnectFlowCookie, steerProviderPriority, providerPatchOfport, nicOfport),
		)
	}

	flows = append(flows,
		fmt.Sprintf("cookie=%s,priority=%d,ip,in_port=%d,actions=mod_dl_dst:%s,output:%d", interconnectFlowCookie, steerFlowPriority, nicOfport, fabricLRPMAC, fabricPatchOfport),
		fmt.Sprintf("cookie=%s,priority=%d,ipv6,in_port=%d,actions=mod_dl_dst:%s,output:%d", interconnectFlowCookie, steerFlowPriority, nicOfport, fabricLRPMAC, fabricPatchOfport),
		fmt.Sprintf("cookie=%s,priority=%d,in_port=%d,actions=output:%d", interconnectFlowCookie, steerFlowPriority, fabricPatchOfport, nicOfport),
	)
	return flows
}

// applyCookieFlows idempotently replaces bridge's cookie-scoped flows with the
// given set. Cookies are scoped per-bridge, so the same interconnectFlowCookie is
// used on both the interconnect bridge and the operator bridge without leaking.
func applyCookieFlows(ctx context.Context, bridge string, flows []string) error {
	if _, err := shared.RunCommand(ctx, "ovs-ofctl", "del-flows", bridge, "cookie="+interconnectFlowCookie+"/-1"); err != nil {
		return fmt.Errorf("failed to clear flows from %s: %w", bridge, err)
	}
	for _, flow := range flows {
		if _, err := shared.RunCommand(ctx, "ovs-ofctl", "add-flow", bridge, flow); err != nil {
			return fmt.Errorf("failed to install flow %q on %s: %w", flow, bridge, err)
		}
	}
	return nil
}

// applyInterconnectFlows idempotently replaces the interconnect bridge's
// cookie-scoped flows with the given set.
func applyInterconnectFlows(ctx context.Context, flows []string) error {
	return applyCookieFlows(ctx, interconnectBridgeName, flows)
}

// applyBridgeSteerFlows idempotently replaces an operator bridge's cookie-scoped
// steering flows with the given set.
func applyBridgeSteerFlows(ctx context.Context, bridge string, flows []string) error {
	return applyCookieFlows(ctx, bridge, flows)
}

// clearBridgeSteerFlows removes the cookie-scoped steering flows MicroOVN
// installed on an operator bridge. Best-effort: detach must never hard-fail
// because the operator may already have removed the bridge concurrently.
func clearBridgeSteerFlows(ctx context.Context, bridge string) {
	if _, err := shared.RunCommand(ctx, "ovs-ofctl", "del-flows", bridge, "cookie="+interconnectFlowCookie+"/-1"); err != nil {
		logger.Warnf("Failed to clear steering flows from operator bridge %s: %v", bridge, err)
	}
}

// teardownInterconnect tears the interconnect datapath down: it clears the
// steering flows on the operator bridges, removes the per-VLAN provider
// ovn-bridge-mappings entries microovn registered (leaving the operator's fabric
// entry intact), and removes the legacy NIC-less interconnect bridge if the
// attach path created it. Idempotent: safe to run when nothing was created.
func teardownInterconnect(ctx context.Context, s microTypes.State) error {
	if owned, err := ownedBridgeTargets(ctx, s); err == nil {
		for _, bridge := range owned {
			clearBridgeSteerFlows(ctx, bridge)
		}
	} else {
		logger.Warnf("Failed to read owned bridges for steering teardown: %v", err)
	}

	if err := removeCollapsedBridgeMappings(ctx, s); err != nil {
		logger.Warnf("Failed to remove collapsed provider mappings: %v", err)
	}

	if _, err := ovnCmd.VSCtl(ctx, s, "--if-exists", "del-br", interconnectBridgeName); err != nil {
		logger.Warnf("Failed to delete interconnect bridge: %v", err)
	}
	return setBridgeMappings(ctx, s, "", nil)
}

// normalizeMAC validates a MAC and returns its canonical lowercase form,
// reporting false for anything that is not a valid unicast address.
func normalizeMAC(raw string) (string, bool) {
	mac, err := net.ParseMAC(strings.TrimSpace(raw))
	if err != nil || len(mac) != 6 || mac[0]&1 != 0 {
		return "", false
	}
	return mac.String(), true
}
