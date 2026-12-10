package bgp

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/canonical/lxd/shared"
	microTypes "github.com/canonical/microcluster/v3/microcluster/types"

	ovnCmd "github.com/canonical/microovn/microovn/ovn/cmd"
)

// isUnnumberedBridgeTarget reports whether a bridge-peering target peers without
// a transit IPv4 (the "discover" sentinel or an explicit IPv6 link-local peer
// list), i.e. the case that must run through the redirect internals rather than
// BIRD-on-the-bridge.
func isUnnumberedBridgeTarget(target bridgeTarget) bool {
	return !hasIPv4Peer(target.Peers)
}

// resolveLRPSwitch resolves the logical switch an LRP is connected to (the
// redirect LSP's home), mirroring the two-hop lookup in resolveAttachTarget.
// Bridge-discover anchors are addressless and only gain a switch so the redirect
// has somewhere to live.
func resolveLRPSwitch(ctx context.Context, s microTypes.State, lrp string) (string, error) {
	lspOut, err := ovnCmd.NBCtlCluster(ctx, s, ovnCmd.DefaultDBStateWait, "--bare", "--columns=name,_uuid",
		"find", "Logical_Switch_Port", "type=router", "options:router-port="+lrp)
	if err != nil {
		return "", err
	}
	lspFields := strings.Fields(strings.TrimSpace(lspOut))
	if len(lspFields) != 2 {
		return "", fmt.Errorf("expected exactly one linking LSP for port %s, found %d", lrp, len(lspFields))
	}
	lspName, lspUUID := lspFields[0], lspFields[1]

	swOut, err := ovnCmd.NBCtlCluster(ctx, s, ovnCmd.DefaultDBStateWait, "--bare", "--columns=name",
		"find", "Logical_Switch", fmt.Sprintf("ports{>=}%s", lspUUID))
	if err != nil {
		return "", err
	}
	switches := parseOvnFind(swOut)
	if len(switches) != 1 {
		return "", fmt.Errorf("expected exactly one logical switch for LSP %s, found %d", lspName, len(switches))
	}
	return switches[0], nil
}

// bridgeRedirectConverged reports whether the unnumbered bridge-peering redirect
// is fully in place: the speaker is a single OVS internal port carrying the
// anchor LRP MAC (so EUI-64 yields the LRP link-local), bound to our redirect
// LSP; the port-mapping points the bridge's port-name at it; and the LRP carries
// routing-protocol-redirect, BGP+BFD, redistribute=nat and periodic RAs.
func bridgeRedirectConverged(ctx context.Context, s microTypes.State, cfg bridgeConfig, target bridgeTarget) bool {
	host, _ := attachInterfaces(target.RouterPort)
	lsp := attachPortName(s.Name(), target.RouterPort)

	linkOut, err := shared.RunCommand(ctx, "ip", "-d", "link", "show", "dev", host)
	if err != nil || !linkHasAddress(linkOut, target.FabricMAC) {
		return false
	}

	// Unnumbered: the speaker must carry no IPv4 and the LRP must still send
	// periodic RAs (the source of the anchor LRP's link-local).
	if cidrs, err := ifaceIPv4CIDRs(ctx, host); err != nil || len(cidrs) != 0 {
		return false
	}
	if send, err := nbGetIfExists(ctx, s, "Logical_Router_Port", target.RouterPort, "ipv6_ra_configs:send_periodic"); err != nil || strings.TrimSpace(send) != "true" {
		return false
	}

	// The internal port is the OVS interface itself, on br-int with our iface-id.
	ifaceID, err := VsctlGetIfExists(ctx, s, "Interface", host, "external_ids", "iface-id")
	if err != nil || strings.TrimSpace(ifaceID) != lsp {
		return false
	}

	mapping, err := VsctlGetIfExists(ctx, s, "Open_vSwitch", ".", "external-ids", "dynamic-routing-port-mapping")
	if err != nil || !mappingContains(mapping, target.PortName, host) {
		return false
	}

	redirect, err := nbGetIfExists(ctx, s, "Logical_Router_Port", target.RouterPort, "options:routing-protocol-redirect")
	if err != nil || strings.TrimSpace(redirect) != lsp {
		return false
	}

	if dr, err := nbGetIfExists(ctx, s, "Logical_Router", target.Router, "options:dynamic-routing"); err != nil || strings.TrimSpace(dr) != "true" {
		return false
	}
	// redistribute=nat keeps northd maintaining the learn table (no VRF here).
	if rd, err := nbGetIfExists(ctx, s, "Logical_Router_Port", target.RouterPort, "options:dynamic-routing-redistribute"); err != nil || !routingProtocolsHas(rd, "nat") {
		return false
	}
	if pn, err := nbGetIfExists(ctx, s, "Logical_Router_Port", target.RouterPort, "options:dynamic-routing-port-name"); err != nil || strings.TrimSpace(pn) != target.PortName {
		return false
	}

	rp, err := nbGetIfExists(ctx, s, "Logical_Router_Port", target.RouterPort, "options:routing-protocols")
	if err != nil || !routingProtocolsHas(rp, "BGP") || !routingProtocolsHas(rp, "BFD") {
		return false
	}

	return true
}

// bridgeRedirectUplink brings the unnumbered bridge-peering redirect in line. It
// is the attach redirect (internal port + routing-protocol-redirect) driven from
// the bridge surface: it reuses the anchor LRP resolved by discoverBridgeTargets,
// keeps the owner's dynamic-routing-port-name (the bridge name) so the anchor
// contract survives, and journals ownership under the bridge-tag so detach and
// the reconciler's bridge loop own it. BIRD sources the LRP LLA via the internal
// port instead of the host bridge LLA.
func bridgeRedirectUplink(ctx context.Context, s microTypes.State, cfg bridgeConfig, target bridgeTarget) error {
	host, _ := attachInterfaces(target.RouterPort)
	lsp := attachPortName(s.Name(), target.RouterPort)

	if bridgeRedirectConverged(ctx, s, cfg, target) {
		return nil
	}

	// Journal ownership under the bridge-tag first so a later transient failure
	// is retried, never half-tracked.
	if err := addOwnedBridge(ctx, s, target.Bridge); err != nil {
		return err
	}

	// Own the dynamic-routing plumbing the redirect needs. The port-name is kept
	// at the owner-set bridge name (the anchor contract), not recomputed.
	at := attachTarget{
		Router:     target.Router,
		Chassis:    s.Name(),
		RouterPort: target.RouterPort,
		MAC:        target.FabricMAC,
		PortName:   target.PortName,
		Peers:      target.Peers,
	}
	if err := ownDynamicRouting(ctx, s, attachConfig{LearnTable: cfg.LearnTable}, at); err != nil {
		return err
	}

	// The redirect LSP lives on the anchor LRP's switch, whose provider localnet
	// must be learn-FDB labelled for the return path.
	sw, err := resolveLRPSwitch(ctx, s, target.RouterPort)
	if err != nil {
		return err
	}
	if err := reconcileUnnumberedLocalnet(ctx, s, sw); err != nil {
		return err
	}

	brInt, err := getOvnIntegrationBridge(ctx, s)
	if err != nil {
		return err
	}
	if _, err := ovnCmd.VSCtl(ctx, s,
		"--may-exist", "add-port", brInt, host,
		"--", "set", "Interface", host,
		"type=internal",
		"external_ids:iface-id="+lsp,
	); err != nil {
		return err
	}

	// The internal port shares the LRP MAC so EUI-64 derives the LRP's
	// link-local; flush any kernel auto-generated (possibly tentative) link-local
	// and pin ours with nodad so it is present and non-tentative.
	for _, args := range [][]string{
		{"link", "set", "dev", host, "address", target.FabricMAC},
		{"link", "set", "dev", host, "up"},
	} {
		if _, err := shared.RunCommand(ctx, "ip", args...); err != nil {
			return err
		}
	}
	lla, err := linkLocalFromMAC(target.FabricMAC)
	if err != nil {
		return err
	}
	if _, err := shared.RunCommand(ctx, "ip", "-6", "addr", "flush", "dev", host, "scope", "link"); err != nil {
		return fmt.Errorf("failed to flush link-local on %s: %w", host, err)
	}
	if _, err := shared.RunCommand(ctx, "ip", "-6", "addr", "add", lla+"/64", "dev", host, "nodad"); err != nil {
		return fmt.Errorf("failed to pin link-local %s on %s: %w", lla, host, err)
	}

	if err := updatePortMapping(ctx, s, target.PortName, host); err != nil {
		return err
	}

	// Remember the owner's pre-attach routing-protocols/RA values (idempotent), so
	// detach restores them rather than deleting the owner's.
	if err := recordOriginalOptions(ctx, s, target.RouterPort); err != nil {
		return fmt.Errorf("failed to snapshot owner's pre-attach options for %s: %w", target.RouterPort, err)
	}

	lrpSet := []string{
		"options:routing-protocols=BGP,BFD",
		"options:routing-protocol-redirect=" + lsp,
		"ipv6_ra_configs:send_periodic=true",
		"ipv6_ra_configs:address_mode=slaac",
		"ipv6_ra_configs:max_interval=4",
		"ipv6_ra_configs:min_interval=3",
	}

	args := []string{
		"--may-exist", "lsp-add", sw, lsp,
		"--", "lsp-set-addresses", lsp, "unknown",
		"--", "set", "Logical_Router_Port", target.RouterPort,
	}
	args = append(args, lrpSet...)
	if _, err := ovnCmd.NBCtlCluster(ctx, s, ovnCmd.DefaultDBStateWait, args...); err != nil {
		return err
	}

	return nil
}

// bridgeRedirectActive reports whether lrp carries the redirect microovn installs
// for an unnumbered bridge-peering target: our redirect LSP and/or the internal
// port.
func bridgeRedirectActive(ctx context.Context, s microTypes.State, lrp string) bool {
	host, _ := attachInterfaces(lrp)
	if _, err := os.Stat("/sys/class/net/" + host); err == nil {
		return true
	}
	lsp := attachPortName(s.Name(), lrp)
	redirect, err := nbGetIfExists(ctx, s, "Logical_Router_Port", lrp, "options:routing-protocol-redirect")
	return err == nil && strings.TrimSpace(redirect) == lsp
}

// bridgeRedirectDetach tears down the unnumbered bridge-peering redirect: the
// internal port, redirect LSP and the LRP/router plumbing microovn owned. The
// bridge itself is operator-owned and never touched.
func bridgeRedirectDetach(ctx context.Context, s microTypes.State, bridge, router, lrp string) error {
	host, _ := attachInterfaces(lrp)
	lsp := attachPortName(s.Name(), lrp)

	redirect, err := nbGetIfExists(ctx, s, "Logical_Router_Port", lrp, "options:routing-protocol-redirect")
	if err != nil {
		return err
	}
	if redirect == "" || strings.TrimSpace(redirect) == lsp {
		if _, err := ovnCmd.NBCtlCluster(ctx, s, ovnCmd.DefaultDBStateWait,
			"--if-exists", "remove", "Logical_Router_Port", lrp, "options", "routing-protocol-redirect",
		); err != nil {
			return err
		}
	}
	if err := restoreOriginalOptions(ctx, s, lrp); err != nil {
		return err
	}

	if _, err := ovnCmd.NBCtlCluster(ctx, s, ovnCmd.DefaultDBStateWait, "--if-exists", "lsp-del", lsp); err != nil {
		return err
	}
	// The internal port is the OVS interface itself.
	if _, err := ovnCmd.VSCtl(ctx, s, "--if-exists", "del-port", host); err != nil {
		return err
	}

	if err := updatePortMapping(ctx, s, bridge, ""); err != nil {
		return err
	}
	if err := removeOwnedBridge(ctx, s, bridge); err != nil {
		return err
	}

	// LRP-level plumbing owned by the redirect (redistribute, port-name).
	rdKey := attachOrigRedistribute + lrp
	if owned, err := restoreOption(ctx, s, rdKey, "Logical_Router_Port", lrp, "dynamic-routing-redistribute"); err != nil {
		return err
	} else if owned {
		if err := clearOptionJournal(ctx, s, rdKey); err != nil {
			return err
		}
	}
	pnKey := attachOrigPortName + lrp
	if owned, err := restoreOption(ctx, s, pnKey, "Logical_Router_Port", lrp, "dynamic-routing-port-name"); err != nil {
		return err
	} else if owned {
		if err := clearOptionJournal(ctx, s, pnKey); err != nil {
			return err
		}
	}

	// Router-level dynamic-routing plumbing (dynamic-routing, vrf-id), using the
	// same journal keys as the numbered bridge path.
	if router != "" {
		if err := restoreBridgeDynamicRouting(ctx, s, router); err != nil {
			return err
		}
	}

	// The redirect also owned localnet_learn_fdb on the anchor's provider
	// localnet; restore it (best-effort if the owner already tore it down).
	if sw, err := resolveLRPSwitch(ctx, s, lrp); err == nil {
		if err := restoreUnnumberedLocalnet(ctx, s, sw); err != nil {
			return err
		}
	}

	return clearOriginalOptions(ctx, s, lrp)
}

// bridgeRedirectBlock renders the unnumbered (redirect) BGP session for a single
// bridge-peering target: it runs on the internal port sharing the anchor LRP's
// link-local and advertises that link-local as the IPv4 next hop (RFC 8950
// extended next hop). A "discover" target accepts any link-local peer and derives
// them dynamically; explicit link-local peers render one pinned session each.
func bridgeRedirectBlock(i int, target bridgeTarget, targetASN uint32, importLine, advProto string) string {
	host, _ := attachInterfaces(target.RouterPort)

	var b strings.Builder
	if !target.Discover && len(target.Peers) > 0 {
		for j, p := range target.Peers {
			fmt.Fprintf(&b, `protocol bgp bridge_%d_peer_%d {
 interface %q;
 local as %d;
 neighbor %s as %d;
 ipv4 {
  next hop self ebgp;
  extended next hop on;
  require extended next hop on;
  %s
  export filter {
%s
  };
 };
 bfd { passive yes; };
}
`, i, j, host, targetASN, p.Address, p.ASN, importLine, bridgeExportFilter(advProto))
		}
		return b.String()
	}

	fmt.Fprintf(&b, `protocol bgp bridge_%d_discover {
 interface %q;
 local as %d;
 neighbor range fe80::/10 external;
 dynamic name "bridge_%d_discover_";
 ipv4 {
  next hop self ebgp;
  extended next hop on;
  require extended next hop on;
  %s
  export filter {
%s
  };
 };
 bfd { passive yes; };
}
`, i, host, targetASN, i, importLine, bridgeExportFilter(advProto))

	return b.String()
}
