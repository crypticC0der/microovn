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

// The interconnect stitches the provider and interconnect localnets together so
// provider traffic can reach the per-chassis BGP router. MicroOVN owns one
// NIC-less OVS bridge (registered under the provider physnet) and the two
// cookie-scoped localnet-to-localnet forwarding rules across it; the logical
// localnets (and their patch ports) are created by the topology owner's
// ovn-controller from that mapping. The bridge-peering steering (on the operator
// bridge, into the fabric localnet patch) lives alongside this and is driven by
// the bridge-peering targets passed to reconcileInterconnect.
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

// interconnectFacts is the small, owner-neutral set of facts the interconnect
// engine needs. The resolver produces it from the provider marker + OVN graph
// structure, so no owner-specific naming is involved.
type interconnectFacts struct {
	// ProviderPhysnet is the provider localnet's options:network_name, used as
	// the physnet key in the ovn-bridge-mappings entry for the interconnect
	// bridge. Both the provider localnet and the interconnect localnet live on
	// this one physnet, so one entry patches them both onto the IC bridge.
	ProviderPhysnet string
	// ProviderLocalnetLSP is the localnet LSP name the provider patch carries
	// in its Port's external_ids:ovn-localnet-port. The interconnect patch is
	// the second patch port that does not match this name.
	ProviderLocalnetLSP string
	// IngressMAC is the ingress (main) router's interconnect-port MAC, which the
	// provider->interconnect forwarding rule rewrites the destination to. Empty
	// until the router port is resolvable (treated as not-ready for flows).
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
	if len(switches) > 1 {
		return facts, false, fmt.Errorf("multiple provider switches (%v); only one is supported", switches)
	}
	providerSwitch := switches[0]

	// The provider localnet LSP is the switch's single type=localnet port. Its
	// options:network_name is the physnet the interconnect bridge must be mapped
	// under. It is read by attribute, never derived from the switch name.
	facts.ProviderLocalnetLSP, err = resolveSwitchLspOfType(ctx, s, providerSwitch, "localnet")
	if err != nil {
		return facts, false, fmt.Errorf("resolving provider localnet port on provider switch %q: %w", providerSwitch, err)
	}

	physnet, err := nbGetIfExists(ctx, s, "Logical_Switch_Port", facts.ProviderLocalnetLSP, "options:network_name")
	if err != nil {
		return facts, false, err
	}
	facts.ProviderPhysnet = strings.TrimSpace(physnet)

	// The main router's interconnect-port MAC is the destination MAC the
	// provider->interconnect flow rewrites to. Empty until the LRP exists
	// (treated as not-ready, never a hard failure).
	ingressLRP, err := resolveInterconnectLrp(ctx, s, facts.ProviderLocalnetLSP, facts.ProviderPhysnet)
	if err != nil {
		return facts, false, err
	}
	mac, err := nbGetIfExists(ctx, s, "Logical_Router_Port", ingressLRP, "mac")
	if err != nil {
		return facts, false, err
	}
	facts.IngressMAC = strings.ToLower(strings.TrimSpace(mac))

	return facts, true, nil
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
	enumArgs := append([]string{"--bare", "--columns=_uuid,name"}, switchLspOfTypeArgs(typ)...)
	lspOut, err := ovnCmd.NBCtlCluster(ctx, s, ovnCmd.DefaultDBStateWait, enumArgs...)
	if err != nil {
		return "", err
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
			return "", err
		}
		if len(parseOvnFind(memberOut)) == 1 {
			candidates = append(candidates, lspName)
		}
	}

	return singleFindName(strings.Join(candidates, "\n"))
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
// interconnect localnet on the physnet is required (a single flat provider
// network).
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

// steerBridge is a bridge-peering target whose NIC traffic must be steered from
// the operator bridge into the fabric localnet patch (the ingress into OVN at the
// chassis fabric LRP). IPv4 is the bridge's own transit address (numbered /32),
// used for the local-delivery exceptions that prevent the blanket steer from
// diverting the bridge's own traffic (including its BGP session). FabricLRPMAC is
// the anchor LRP's MAC (the chassis fabric LRP) the blanket steer rewrites the
// FIP frame's destination to, and FabricPhysnet is the physnet br-bgp is
// registered under (read from ovn-bridge-mappings), which makes ovn-controller
// patch the fabric localnet port onto the bridge.
type steerBridge struct {
	Name          string
	IPv4          netip.Addr
	FabricLRPMAC  string
	FabricPhysnet string
}

// reconcileInterconnect brings the interconnect bridge, its ovn-bridge-mappings
// entries and its forwarding rules in line with the resolved owner topology. The
// operator bridges are the active bridge-peering targets whose NIC traffic is
// steered into the fabric localnet patch. It tears the bridge down when the
// topology is absent.
func reconcileInterconnect(ctx context.Context, s microTypes.State, bridges []steerBridge) error {
	facts, present, err := resolveInterconnect(ctx, s)
	if err != nil {
		return err
	}
	if !present || facts.ProviderPhysnet == "" {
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
	}

	if err := ensureInterconnect(ctx, s, facts.ProviderPhysnet, bridges); err != nil {
		return err
	}

	return reconcileInterconnectFlows(ctx, s, facts, bridges)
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

// bridgeMapping ensures the mapping carries "physnet:bridge" — the fabric entry
// for a bridge-peering bridge — replacing any existing entry for the same bridge
// so a changed fabric physnet converges. Every unrelated entry is preserved, and
// an empty physnet leaves the mapping untouched (the operator owns the fabric
// bridge mapping; MicroOVN only ever registers it, never removes it).
func bridgeMapping(current, bridge, physnet string) string {
	if physnet == "" {
		return current
	}
	var entries []string
	for _, entry := range strings.Split(current, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		_, b, ok := strings.Cut(entry, ":")
		if ok && b == bridge {
			continue
		}
		entries = append(entries, entry)
	}
	entries = append(entries, physnet+":"+bridge)
	sort.Strings(entries)
	return strings.Join(entries, ",")
}

// mappingPhysnet returns the physnet the given bridge is registered under in a
// physnet:bridge mapping string, if any.
func mappingPhysnet(current, bridge string) (string, bool) {
	for _, entry := range strings.Split(current, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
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

// reconcileInterconnectFlows installs (or refreshes) the forwarding rules once
// the patches and the MACs are ready; otherwise it waits for the next tick. It
// never hard-fails a half-formed topology. The two localnet-to-localnet flows are
// always installed on the interconnect bridge; each active bridge-peering bridge
// additionally gets its fabric-localnet-patch steering flows.
func reconcileInterconnectFlows(ctx context.Context, s microTypes.State, facts interconnectFacts, bridges []steerBridge) error {
	mac, ok := normalizeMAC(facts.IngressMAC)
	if !ok {
		logger.Debugf("Interconnect ingress MAC %q is not resolvable yet; waiting", facts.IngressMAC)
		return nil
	}

	provider, interconnect, ready, err := interconnectPatchOfports(ctx, s, facts.ProviderLocalnetLSP)
	if err != nil {
		return err
	}
	if !ready {
		logger.Debugf("Interconnect patch ports are not ready yet; waiting")
		return nil
	}

	if err := applyInterconnectFlows(ctx, interconnectFlows(provider, interconnect, mac)); err != nil {
		return err
	}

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

		fabricPatch, ok, err := bridgePatchOfport(ctx, s, bridge.Name)
		if err != nil {
			return err
		}
		if !ok {
			logger.Debugf("Operator bridge %s fabric localnet patch ofport is not ready yet; waiting", bridge.Name)
			continue
		}

		if err := applyBridgeSteerFlows(ctx, bridge.Name, bridgeSteerFlows(nic, fabricPatch, bridge.IPv4, fabricMAC)); err != nil {
			return err
		}
	}

	return nil
}

// bridgePatchOfport resolves the single type=patch port on the operator bridge —
// the fabric localnet patch ovn-controller creates from the fabric physnet
// mapping. It reports not-ready when the patch is absent or its ofport is not
// yet assigned, and errors if more than one patch port exists (steering a bridge
// with several fabric patches is not supported).
func bridgePatchOfport(ctx context.Context, s microTypes.State, bridge string) (int, bool, error) {
	out, err := ovnCmd.VSCtl(ctx, s, "list-ports", bridge)
	if err != nil {
		return 0, false, err
	}

	var patch int
	for _, port := range strings.Fields(out) {
		ifaceType, err := VsctlGetIfExists(ctx, s, "Interface", port, "type", "")
		if err != nil {
			return 0, false, err
		}
		if strings.TrimSpace(ifaceType) != "patch" {
			continue
		}
		ofport, ok, err := interfaceOfport(ctx, s, port)
		if err != nil {
			return 0, false, err
		}
		if !ok {
			continue
		}
		if patch != 0 {
			return 0, false, fmt.Errorf("operator bridge %s has multiple patch ports (%s); steering a single fabric localnet patch is not supported", bridge, port)
		}
		patch = ofport
	}
	if patch == 0 {
		return 0, false, nil
	}
	return patch, true, nil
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
// local-delivery exceptions above the blanket steer, then the blanket steer
// itself, then the return path. The exceptions divert traffic addressed to the
// bridge's own IPv4 (its BGP transit address) and link-local IPv6 to the normal
// L2 pipeline rather than into the fabric localnet patch, so the bridge's own IP
// stack (and BGP session) keeps working. The blanket steer then diverts all other
// IPv4/IPv6 NIC traffic into the fabric localnet patch, rewriting the frame's
// destination to the chassis fabric LRP's MAC (the FIP frame arrives with the
// bridge MAC, which OVN will not route otherwise), and everything that comes back
// from the fabric patch is returned to the NIC.
func bridgeSteerFlows(nicOfport, fabricPatchOfport int, bridgeIPv4 netip.Addr, fabricLRPMAC string) []string {
	flows := []string{
		fmt.Sprintf("cookie=%s,priority=%d,ip,in_port=%d,nw_dst=%s/32,actions=NORMAL", interconnectFlowCookie, steerExceptionPriority, nicOfport, bridgeIPv4),
		fmt.Sprintf("cookie=%s,priority=%d,ipv6,in_port=%d,ipv6_dst=fe80::/10,actions=NORMAL", interconnectFlowCookie, steerExceptionPriority, nicOfport),
		fmt.Sprintf("cookie=%s,priority=%d,ip,in_port=%d,actions=mod_dl_dst:%s,output:%d", interconnectFlowCookie, steerFlowPriority, nicOfport, fabricLRPMAC, fabricPatchOfport),
		fmt.Sprintf("cookie=%s,priority=%d,ipv6,in_port=%d,actions=mod_dl_dst:%s,output:%d", interconnectFlowCookie, steerFlowPriority, nicOfport, fabricLRPMAC, fabricPatchOfport),
		fmt.Sprintf("cookie=%s,priority=%d,in_port=%d,actions=output:%d", interconnectFlowCookie, steerFlowPriority, fabricPatchOfport, nicOfport),
	}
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

// teardownInterconnect removes the interconnect bridge (and its flows) and its
// ovn-bridge-mappings entries, and clears the steering flows it installed on the
// operator bridges. The fabric physnet -> br-bgp mapping stays (the operator owns
// it). Idempotent: safe to run when nothing was created.
func teardownInterconnect(ctx context.Context, s microTypes.State) error {
	if owned, err := ownedBridgeTargets(ctx, s); err == nil {
		for _, bridge := range owned {
			clearBridgeSteerFlows(ctx, bridge)
		}
	} else {
		logger.Warnf("Failed to read owned bridges for steering teardown: %v", err)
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
