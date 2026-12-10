package bgp

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/logger"
	microTypes "github.com/canonical/microcluster/v3/microcluster/types"

	"github.com/canonical/microovn/microovn/api/types"
	ovnCmd "github.com/canonical/microovn/microovn/ovn/cmd"
	"github.com/canonical/microovn/microovn/ovn/paths"
	"github.com/canonical/microovn/microovn/snap"
)

// birdConfigMu serialises applyBirdConfig, which the reconciler and `microovn
// setup bird` can both call concurrently (they share the candidate file and the
// running config file).
var birdConfigMu sync.Mutex

// Attach mode markers. Attach lets MicroOVN attach BIRD to an externally owned
// logical router port via native OVN routing-protocol-redirect, instead of
// owning the whole BGP topology (which is what the managed path does).
const (
	// BgpAttachedTag is the Open_vSwitch external-id key that records the
	// comma-separated list of logical router ports this chassis has attached
	// to. It lives in the local OVS DB (not the NB), so it survives a topology
	// owner rewriting NB external_ids (for cleanup), and it is inherently
	// chassis-scoped.
	BgpAttachedTag = "microovn-bgp-attached"
	// BgpAttachMarker triggers attach mode when set to "true" on a
	// Logical_Router_Port.
	BgpAttachMarker = "microovn-bgp-attach"
	// BgpPeersKey lists the eBGP peers on an attach Logical_Router_Port.
	BgpPeersKey = "microovn-bgp-peers"
)

// Open_vSwitch external-id keys for the chassis-wide attach knobs.
const (
	attachAsnKey       = "microovn-bgp-asn"
	attachRouterIDKey  = "microovn-bgp-router-id"
	attachAdvertiseKey = "microovn-bgp-advertise-table"
	attachImportKey    = "microovn-bgp-import-filter"
)

// attach table-id defaults. Neutron convention: the chassis router learn-table
// is VRF id 10 and the main router advertise-table is VRF id 42 (Neutron's
// get_chassis_router_vrf_id / get_main_router_vrf_id). MicroOVN adopts these so
// the producer table and its own tables match with zero per-node configuration.
// Both remain owner-overridable via the microovn-bgp-advertise-table knob and
// an owner-set options:dynamic-routing-vrf-id.
const (
	defaultLearnTable     uint32 = 10
	defaultAdvertiseTable uint32 = 42
)

// Open_vSwitch external-id key prefixes used to remember the owner's pre-attach
// Logical_Router_Port option values, so detach can restore them instead of
// deleting an externally owned router's configuration. The full key is the
// prefix + the LRP name.
const (
	attachOrigRoutingProtocols = "microovn-bgp-orig-routing-protocols."
	attachOrigRA               = "microovn-bgp-orig-ipv6-ra."
)

// Open_vSwitch external-id key prefixes used to remember the owner's pre-attach
// dynamic-routing plumbing values that microovn now owns (v2), so detach can
// restore them. The router-level options (dynamic-routing, vrf-id) are keyed by
// the logical router name; the LRP-level options (maintain-vrf, port-name) are
// keyed by the LRP name.
const (
	attachOrigDynamicRouting = "microovn-bgp-orig-dynamic-routing."
	attachOrigVrfID          = "microovn-bgp-orig-vrf-id."
	attachOrigMaintainVrf    = "microovn-bgp-orig-maintain-vrf."
	attachOrigPortName       = "microovn-bgp-orig-port-name."
	attachOrigRedistribute   = "microovn-bgp-orig-redistribute."
	attachOrigLearnFdb       = "microovn-bgp-orig-learn-fdb."
)

// attachOrigEmpty is the sentinel stored in the journal when the owner had no
// pre-attach value for a key. OVS external_ids cannot hold an empty value
// ("argument does not end in '=' followed by a value"), so an empty original is
// recorded explicitly.
const attachOrigEmpty = "-"

// attachTarget is the resolved attachment point for a single externally owned
// LRP tagged with BgpAttachMarker.
type attachTarget struct {
	// Router is the logical router owning the LRP (derived).
	Router string
	// Chassis is the chassis the router is pinned to via options:chassis
	// (empty when the owner did not pin it).
	Chassis string
	// RouterPort is the tagged LRP (the marker location).
	RouterPort string
	// Switch is the logical switch connected to the LRP (derived, 2 hops).
	Switch string
	// MAC is the explicit LRP mac.
	MAC string
	// PortName is options:dynamic-routing-port-name on the LRP. MicroOVN
	// owns this key in v2: it is computed (attachUplinkPortName — the opaque
	// attach key when numbered, the internal-port interface itself when
	// unnumbered), not read from the owner, and it is the key in the
	// chassis-local dynamic-routing-port-mapping that ties the LRP to the
	// speaker interface.
	PortName string
	// Peers are the eBGP peers from BgpPeersKey on the LRP.
	Peers []types.Peer
	// LocalIP is the local IPv4 transit prefix the LRP carries in its
	// `networks` (the redirect port shares IP+MAC with the LRP, so the LRP's
	// own address is the veth and BIRD `local` address; netip.Prefix preserves
	// the literal host bits, so this is both the address and the containment
	// mask). The zero value means the uplink is unnumbered.
	LocalIP netip.Prefix
	// LearnTable is the VRF table the target's LRP announces routes into. It is
	// resolved from the target's router (owner-set dynamic-routing-vrf-id, or
	// the router's dynamic-routing tunnel_key) so multiple provider routers can
	// each ride their own table. Zero means the router pinned none and the
	// chassis-wide default (cfg.LearnTable) applies.
	LearnTable uint32
	// LocalASN is a per-target ASN override (0 = use the chassis-wide default),
	// read from the LRP's microovn-bgp-asn external-id.
	LocalASN uint32
	// AdvertiseTable is a per-target advertise-table override (0 = chassis-wide
	// default), read from the LRP's microovn-bgp-advertise-table external-id.
	AdvertiseTable uint32
	// ImportPolicy is a per-target import-filter override (ImportSet reports
	// whether one was declared), read from the LRP's
	// microovn-bgp-import-filter external-id.
	ImportPolicy importPolicy
	ImportSet    bool
}

// attachConfig is the resolved, chassis-wide desired attach state.
type attachConfig struct {
	RouterID       string
	LocalASN       uint32
	AdvertiseTable uint32
	LearnTable     uint32
	ImportPolicy   importPolicy
	Targets        []attachTarget
	// Underlay is the composed host/fabric underlay (optional). When set, the
	// attach render composes it underneath itself into one bird.conf.
	Underlay *UnderlayConfig
}

// importPolicy describes which routes BIRD accepts from attach peers. The zero
// value is the default: import only the default route (0.0.0.0/0), matching the
// classic spine-leaf contract where a leaf compute needs nothing but a default
// from its ToR.
type importPolicy struct {
	// All imports every route the peer sends (overrides Prefixes).
	All bool
	// Prefixes are additional prefixes accepted in addition to the always
	// imported default route. Set only when the external-id is a comma-separated
	// prefix list.
	Prefixes []netip.Prefix
}

// maxImportPrefixes caps the number of explicit prefixes an operator may list,
// keeping the rendered BIRD filter sane and the failure mode obvious.
const maxImportPrefixes = 32

// parseImportPolicy parses the microovn-bgp-import-filter external-id. The
// accepted forms are "default" (or unset) for the default-only import, "all"
// for an unrestricted import, or a comma-separated list of IPv4 prefixes that
// are accepted in addition to the default route. Each listed prefix is matched
// inclusively (the prefix and all its subnets, rendered as BIRD `prefix+`), so
// an aggregate like 172.0.0.0/8 imports every more-specific route within it.
// The default route itself is always imported, so listing it is rejected.
func parseImportPolicy(raw string) (importPolicy, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "default" {
		return importPolicy{}, nil
	}
	if raw == "all" {
		return importPolicy{All: true}, nil
	}

	var p importPolicy
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		prefix, err := netip.ParsePrefix(entry)
		if err != nil {
			return importPolicy{}, fmt.Errorf("invalid %s prefix %q: %w", attachImportKey, entry, err)
		}
		if !prefix.Addr().Is4() {
			return importPolicy{}, fmt.Errorf("%s prefix %q is not IPv4", attachImportKey, prefix)
		}
		if prefix.Bits() == 0 {
			return importPolicy{}, fmt.Errorf("%s prefix %q is the whole IPv4 space, which is always imported", attachImportKey, prefix)
		}
		p.Prefixes = append(p.Prefixes, prefix)
	}
	if len(p.Prefixes) == 0 {
		return importPolicy{}, fmt.Errorf("%s lists no prefixes", attachImportKey)
	}
	if len(p.Prefixes) > maxImportPrefixes {
		return importPolicy{}, fmt.Errorf("%s lists %d prefixes (max %d)", attachImportKey, len(p.Prefixes), maxImportPrefixes)
	}
	return p, nil
}

// importCond returns the BIRD filter condition for the routes accepted from a
// peer (the default route plus any configured prefixes). The empty string means
// "import all" (no filter).
func (p importPolicy) importCond() string {
	switch {
	case p.All:
		return ""
	case len(p.Prefixes) > 0:
		return "net = 0.0.0.0/0 || net ~ [ " + joinImportPrefixes(p.Prefixes) + " ]"
	default:
		return "net = 0.0.0.0/0"
	}
}

// importLine renders the `import` line for a BGP protocol.
func (p importPolicy) importLine() string {
	if cond := p.importCond(); cond == "" {
		return "import all;"
	}
	return "import filter { if " + p.importCond() + " then accept; reject; };"
}

// pipeExportFilter renders the pipe's export filter body (without the braces)
// that forwards the imported routes into the VRF's learned table. It must match
// the BGP import policy, otherwise imported non-default routes would never
// reach the VRF.
func (p importPolicy) pipeExportFilter() string {
	if p.All {
		return "if source = RTS_BGP then accept; reject;"
	}
	return "if source = RTS_BGP && (" + p.importCond() + ") then accept; reject;"
}

// joinImportPrefixes renders prefixes as the body of a BIRD prefix set. Each
// prefix is rendered with BIRD's `+` shorthand (=prefix and all its subnets=),
// so a listed aggregate (e.g. 172.0.0.0/8) imports every more-specific route a
// fabric advertises within it, not just the exact aggregate itself.
func joinImportPrefixes(prefixes []netip.Prefix) string {
	parts := make([]string, len(prefixes))
	for i, p := range prefixes {
		parts[i] = p.String() + "+"
	}
	return strings.Join(parts, ", ")
}

// attachInterfaces returns deterministic Linux veth names keyed off the LRP
// name, independent of any long logical name. The host side carries the
// router-port MAC and sits in the OVN VRF; the ovs side is bound to br-int.
func attachInterfaces(routerPort string) (host string, ovs string) {
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(routerPort)))[:8]
	return "mp" + hash + "b", "mp" + hash + "o"
}

// attachPortName identifies the redirect LSP for an attachment without
// colliding with the router port it attaches to.
func attachPortName(chassis string, routerPort string) string {
	_, ovs := attachInterfaces(routerPort)
	return "microovn-bgp-" + chassis + "-" + ovs
}

// attachUplinkPortName returns the dynamic-routing-port-name (and the
// dynamic-routing-port-mapping key) for a target. Numbered stays the opaque
// per-chassis key; unnumbered is the speaker interface itself (an OVS internal
// port), so the mapping collapses to "<name>=<name>" mirroring bridge-peering's
// no-VRF learn model.
func attachUplinkPortName(chassis, routerPort string, unnumbered bool) string {
	if unnumbered {
		host, _ := attachInterfaces(routerPort)
		return host
	}
	return attachPortName(chassis, routerPort)
}

// linkLocalFromMAC derives the IPv6 link-local address OVN assigns to a logical
// router port from its MAC (modified EUI-64). The unnumbered speaker interface
// shares the LRP's MAC, so its EUI-64 link-local is the LRP's link-local - the
// exact source address BIRD must use.
func linkLocalFromMAC(mac string) (string, error) {
	hw, err := net.ParseMAC(mac)
	if err != nil || len(hw) != 6 {
		return "", fmt.Errorf("invalid MAC %q", mac)
	}
	eui := []byte{hw[0] ^ 0x02, hw[1], hw[2], 0xff, 0xfe, hw[3], hw[4], hw[5]}
	var ip [16]byte
	ip[0], ip[1] = 0xfe, 0x80
	copy(ip[8:], eui)
	return netip.AddrFrom16(ip).String(), nil
}

// ownedAttachPorts returns the logical-router-port names this chassis has
// recorded as attached in the local OVS ownership journal.
func ownedAttachPorts(ctx context.Context, s microTypes.State) ([]string, error) {
	return ownedPortsByTag(ctx, s, BgpAttachedTag)
}

// ownedPortsByTag returns the values recorded in the local OVS ownership journal
// for the given external-id key (a comma-separated list).
func ownedPortsByTag(ctx context.Context, s microTypes.State, tag string) ([]string, error) {
	raw, err := VsctlGetIfExists(ctx, s, "Open_vSwitch", ".", "external-ids", tag)
	if err != nil {
		return nil, err
	}
	var ports []string
	for _, p := range strings.Split(raw, ",") {
		p = strings.TrimSpace(p)
		if p != "" {
			ports = append(ports, p)
		}
	}
	return ports, nil
}

// addOwnedPort records lrp in the local ownership journal, idempotently.
func addOwnedPort(ctx context.Context, s microTypes.State, lrp string) error {
	return addOwnedPortByTag(ctx, s, BgpAttachedTag, lrp)
}

// addOwnedPortByTag records value in the ownership journal keyed by tag,
// idempotently.
func addOwnedPortByTag(ctx context.Context, s microTypes.State, tag, value string) error {
	ports, err := ownedPortsByTag(ctx, s, tag)
	if err != nil {
		return err
	}
	for _, p := range ports {
		if p == value {
			return nil
		}
	}
	ports = append(ports, value)
	return writeOwnedPortsByTag(ctx, s, tag, ports)
}

// removeOwnedPort drops lrp from the local ownership journal.
func removeOwnedPort(ctx context.Context, s microTypes.State, lrp string) error {
	return removeOwnedPortByTag(ctx, s, BgpAttachedTag, lrp)
}

// removeOwnedPortByTag drops value from the ownership journal keyed by tag.
func removeOwnedPortByTag(ctx context.Context, s microTypes.State, tag, value string) error {
	ports, err := ownedPortsByTag(ctx, s, tag)
	if err != nil {
		return err
	}
	out := ports[:0]
	for _, p := range ports {
		if p != value {
			out = append(out, p)
		}
	}
	return writeOwnedPortsByTag(ctx, s, tag, out)
}

func writeOwnedPorts(ctx context.Context, s microTypes.State, ports []string) error {
	return writeOwnedPortsByTag(ctx, s, BgpAttachedTag, ports)
}

func writeOwnedPortsByTag(ctx context.Context, s microTypes.State, tag string, ports []string) error {
	if len(ports) == 0 {
		_, err := ovnCmd.VSCtl(ctx, s, "remove", "Open_vSwitch", ".", "external_ids", tag)
		return err
	}
	_, err := ovnCmd.VSCtl(ctx, s, "set", "Open_vSwitch", ".", "external_ids:"+tag+"="+strings.Join(ports, ","))
	return err
}

// alreadyAttached reports whether a target already carries our own redirect
// option (i.e. a previous attach whose local journal was lost). Such a target is
// re-journaled and repaired rather than rejected by preflight.
func alreadyAttached(ctx context.Context, s microTypes.State, target attachTarget) bool {
	redirect, err := nbGetIfExists(ctx, s, "Logical_Router_Port", target.RouterPort, "options:routing-protocol-redirect")
	if err != nil {
		return false
	}
	return strings.TrimSpace(redirect) == attachPortName(s.Name(), target.RouterPort)
}

// attachRedirectIsOurs reports whether lrp already carries our own redirect
// option, i.e. it was previously attached and rendered. Unlike alreadyAttached it
// returns the NB read error, so the caller can distinguish "not ours" from
// "can't tell" (a transient error must not be treated as "not ours").
func attachRedirectIsOurs(ctx context.Context, s microTypes.State, lrp string) (bool, error) {
	redirect, err := nbGetIfExists(ctx, s, "Logical_Router_Port", lrp, "options:routing-protocol-redirect")
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(redirect) == attachPortName(s.Name(), lrp), nil
}

// nbGetIfExists returns a column value from ovn-nbctl, treating a missing key
// as an empty string (mirroring VsctlGetIfExists in redirect.go).
func nbGetIfExists(ctx context.Context, s microTypes.State, table, row, column string) (string, error) {
	result, err := ovnCmd.NBCtlCluster(ctx, s, ovnCmd.DefaultDBStateWait, "--if-exists", "get", table, row, column)
	if err != nil && !strings.Contains(fmt.Sprintf("%v", err), "no key") {
		return "", err
	}
	return strings.Trim(strings.TrimSpace(result), "\""), nil
}

// recordOriginalOptions stashes the owner's pre-attach routing-protocols and
// ipv6_ra_configs values for lrp in the local OVS journal, so detach can restore
// them rather than delete externally owned configuration. It is idempotent: it
// records a key only if the journal entry is absent, so re-running a half-done
// attach never overwrites the owner's original with our own values. It returns
// an error if the owner's routing-protocols could not be read OR journaled — the
// caller must not stamp routing-protocols then, because detach would have no
// record to restore and would delete the owner's real value. The reconciler
// retries on the next attach. RA read/write failures are logged and skipped
// per-key (they are not destructive on detach).
func recordOriginalOptions(ctx context.Context, s microTypes.State, lrp string) error {
	origRP, err := nbGetIfExists(ctx, s, "Logical_Router_Port", lrp, "options:routing-protocols")
	if err != nil {
		// Do not journal an empty sentinel here: restoreOriginalOptions treats the
		// sentinel as "owner had none" and would delete the owner's real
		// routing-protocols on detach. Fail the snapshot so the caller does not
		// stamp routing-protocols; the reconciler re-attempts on the next attach.
		return fmt.Errorf("failed to read pre-attach routing-protocols for %s: %w", lrp, err)
	}
	origRP = strings.TrimSpace(origRP)

	rpKey := attachOrigRoutingProtocols + lrp
	existing, err := VsctlGetIfExists(ctx, s, "Open_vSwitch", ".", "external-ids", rpKey)
	if err != nil {
		return fmt.Errorf("failed to read journal key %s for %s: %w", rpKey, lrp, err)
	}
	if existing == "" {
		rpVal := origRP
		if rpVal == "" {
			rpVal = attachOrigEmpty
		}
		if _, err := ovnCmd.VSCtl(ctx, s, "set", "Open_vSwitch", ".", "external_ids:"+rpKey+"="+rpVal); err != nil {
			return fmt.Errorf("failed to record pre-attach routing-protocols for %s: %w", lrp, err)
		}
	}

	raKey := attachOrigRA + lrp
	if existing, err := VsctlGetIfExists(ctx, s, "Open_vSwitch", ".", "external-ids", raKey); err == nil && existing == "" {
		var parts []string
		for _, k := range []string{"send_periodic", "address_mode", "max_interval", "min_interval"} {
			v, err := nbGetIfExists(ctx, s, "Logical_Router_Port", lrp, "ipv6_ra_configs:"+k)
			if err != nil {
				logger.Warnf("Failed to read pre-attach ipv6_ra_configs:%s for %s: %v", k, lrp, err)
				v = ""
			}
			if strings.TrimSpace(v) != "" {
				parts = append(parts, k+"="+strings.TrimSpace(v))
			}
		}
		raVal := strings.Join(parts, "|")
		if raVal == "" {
			raVal = attachOrigEmpty
		}
		if _, err := ovnCmd.VSCtl(ctx, s, "set", "Open_vSwitch", ".", "external_ids:"+raKey+"="+raVal); err != nil {
			logger.Warnf("Failed to record pre-attach ipv6_ra_configs for %s: %v", lrp, err)
		}
	}
	return nil
}

// restoreOriginalOptions puts back the owner's pre-attach routing-protocols and
// ipv6_ra_configs values (removing them if they were originally unset). While
// attached the LRP's routing-protocols is BGP,BFD; on detach the owner's full
// original (which may omit BFD, or include only BGP) is restored here. It does
// NOT clear the journal — detach clears it (=clearOriginalOptions) only once the
// whole detach (including the final owned-port removal) has succeeded. This
// keeps the record available for the reconciler's retry if any later detach step
// fails transiently: a re-run of this restore is idempotent, whereas an
// already-gone journal would take the "owner had none" branch and delete the
// value just restored. A journal read failure is returned as an error rather than
// treated as "owner had none" for the same reason. When the record is genuinely
// absent (a lost journal), this removes the whole routing-protocols option and is
// therefore best-effort.
func restoreOriginalOptions(ctx context.Context, s microTypes.State, lrp string) error {
	rpKey := attachOrigRoutingProtocols + lrp
	origRP, err := VsctlGetIfExists(ctx, s, "Open_vSwitch", ".", "external-ids", rpKey)
	if err != nil {
		// A failed read must not be treated as "owner had none": that would make
		// the empty branch below delete the owner's real routing-protocols. Fail
		// the restore so detach keeps the journal and the reconciler retries.
		return fmt.Errorf("failed to read journal %s for %s: %w", rpKey, lrp, err)
	}
	raKey := attachOrigRA + lrp
	origRA, err := VsctlGetIfExists(ctx, s, "Open_vSwitch", ".", "external-ids", raKey)
	if err != nil {
		return fmt.Errorf("failed to read journal %s for %s: %w", raKey, lrp, err)
	}

	// routing-protocols: restore the original value, or remove it if the owner
	// had none (recorded as the empty sentinel, or never recorded — best-effort).
	if origRP == "" || origRP == attachOrigEmpty {
		if _, err := ovnCmd.NBCtlCluster(ctx, s, ovnCmd.DefaultDBStateWait, "--if-exists", "remove", "Logical_Router_Port", lrp, "options", "routing-protocols"); err != nil {
			return err
		}
	} else if _, err := ovnCmd.NBCtlCluster(ctx, s, ovnCmd.DefaultDBStateWait, "--if-exists", "set", "Logical_Router_Port", lrp, "options:routing-protocols="+origRP); err != nil {
		return err
	}

	orig := map[string]string{}
	for _, kv := range strings.Split(origRA, "|") {
		kv = strings.TrimSpace(kv)
		if kv == "" || kv == attachOrigEmpty {
			continue
		}
		if i := strings.Index(kv, "="); i >= 0 {
			orig[kv[:i]] = kv[i+1:]
		}
	}
	for _, k := range []string{"send_periodic", "address_mode", "max_interval", "min_interval"} {
		if v, ok := orig[k]; ok {
			if _, err := ovnCmd.NBCtlCluster(ctx, s, ovnCmd.DefaultDBStateWait, "--if-exists", "set", "Logical_Router_Port", lrp, "ipv6_ra_configs:"+k+"="+v); err != nil {
				return err
			}
		} else if _, err := ovnCmd.NBCtlCluster(ctx, s, ovnCmd.DefaultDBStateWait, "--if-exists", "remove", "Logical_Router_Port", lrp, "ipv6_ra_configs", k); err != nil {
			return err
		}
	}
	return nil
}

// clearOriginalOptions removes the journaled pre-attach originals for lrp. It is
// the detach-completion step: detachPort calls it only after the whole detach
// (including removeOwnedPort) has succeeded, so a partially-failed detach keeps
// the journal and the reconciler's retry re-runs restoreOriginalOptions
// idempotently instead of deleting the owner's values.
func clearOriginalOptions(ctx context.Context, s microTypes.State, lrp string) error {
	rpKey := attachOrigRoutingProtocols + lrp
	raKey := attachOrigRA + lrp
	if _, err := ovnCmd.VSCtl(ctx, s, "remove", "Open_vSwitch", ".", "external_ids", rpKey, raKey); err != nil {
		return fmt.Errorf("failed to clear journal %s for %s: %w", rpKey, lrp, err)
	}
	return nil
}

// ownOption journals (once) the current value of a scalar NB map option and sets
// it to want, so detach can restore the owner's original. It is idempotent: the
// journal entry is written only on the first call, so a half-done attach that is
// re-run never overwrites the owner's original with microovn's own value. The
// journal key is the OVS external-id key (journalPrefix concatenated with the
// object name, e.g. attachOrigMaintainVrf+routerPort).
func ownOption(ctx context.Context, s microTypes.State, journalKey, table, row, option, want string) error {
	existing, err := VsctlGetIfExists(ctx, s, "Open_vSwitch", ".", "external-ids", journalKey)
	if err != nil {
		return err
	}
	if existing == "" {
		prior, err := nbGetIfExists(ctx, s, table, row, "options:"+option)
		if err != nil {
			return err
		}
		prior = strings.TrimSpace(prior)
		if prior == "" {
			prior = attachOrigEmpty
		}
		if _, err := ovnCmd.VSCtl(ctx, s, "set", "Open_vSwitch", ".", "external_ids:"+journalKey+"="+prior); err != nil {
			return err
		}
	}
	if _, err := ovnCmd.NBCtlCluster(ctx, s, ovnCmd.DefaultDBStateWait, "--if-exists", "set", table, row, "options:"+option+"="+want); err != nil {
		return err
	}
	return nil
}

// restoreOption puts back the journaled pre-attach value of a scalar NB map
// option, reporting whether microovn actually owned that option. A missing
// journal entry means microovn never owned the option (e.g. an owner-set
// dynamic-routing-vrf-id was respected, not touched), so it is left alone and
// owned=false is returned. A journaled sentinel means the owner had none, so the
// option is removed. A journal read failure is an error (never treated as "owner
// had none"); the caller clears the journal afterward only once the whole detach
// has succeeded.
func restoreOption(ctx context.Context, s microTypes.State, journalKey, table, row, option string) (bool, error) {
	orig, err := VsctlGetIfExists(ctx, s, "Open_vSwitch", ".", "external-ids", journalKey)
	if err != nil {
		return false, fmt.Errorf("failed to read journal %s: %w", journalKey, err)
	}
	if orig == "" {
		return false, nil
	}
	if orig == attachOrigEmpty {
		if _, err := ovnCmd.NBCtlCluster(ctx, s, ovnCmd.DefaultDBStateWait, "--if-exists", "remove", table, row, "options", option); err != nil {
			return false, err
		}
		return true, nil
	}
	_, err = ovnCmd.NBCtlCluster(ctx, s, ovnCmd.DefaultDBStateWait, "--if-exists", "set", table, row, "options:"+option+"="+orig)
	if err != nil {
		return false, err
	}
	return true, nil
}

// clearOptionJournal removes a single ownership-journal key from Open_vSwitch.
func clearOptionJournal(ctx context.Context, s microTypes.State, journalKey string) error {
	if _, err := ovnCmd.VSCtl(ctx, s, "remove", "Open_vSwitch", ".", "external_ids", journalKey); err != nil {
		return fmt.Errorf("failed to clear journal %s: %w", journalKey, err)
	}
	return nil
}

// ownDynamicRouting sets the dynamic-routing plumbing microovn owns in v2, so
// the owner no longer has to hand-configure it. The router gains
// dynamic-routing=true and (only when absent) the shared chassis learn-table id.
// A numbered LRP additionally gains dynamic-routing-maintain-vrf=true (it owns a
// veth in the VRF); an unnumbered LRP gains dynamic-routing-redistribute=nat
// instead (no VRF). Both get the computed dynamic-routing-port-name. Each prior
// value is journaled so detach restores it.
func ownDynamicRouting(ctx context.Context, s microTypes.State, cfg attachConfig, target attachTarget) error {
	rKey := attachOrigDynamicRouting + target.Router
	if err := ownOption(ctx, s, rKey, "Logical_Router", target.Router, "dynamic-routing", "true"); err != nil {
		return fmt.Errorf("failed to set dynamic-routing on router %s: %w", target.Router, err)
	}

	// dynamic-routing-vrf-id is respected when the owner set one; it is written
	// only when absent so a deployment can pin a deterministic learn-table.
	if current, err := nbGetIfExists(ctx, s, "Logical_Router", target.Router, "options:dynamic-routing-vrf-id"); err != nil {
		return err
	} else if strings.TrimSpace(current) == "" {
		if err := ownOption(ctx, s, attachOrigVrfID+target.Router, "Logical_Router", target.Router, "dynamic-routing-vrf-id", strconv.FormatUint(uint64(effectiveLearnTable(cfg, target)), 10)); err != nil {
			return fmt.Errorf("failed to set dynamic-routing-vrf-id on router %s: %w", target.Router, err)
		}
	}

	// LRP-level: a numbered uplink needs its veth enslaved to the OVN VRF
	// (maintain-vrf); the unnumbered internal-port uplink has no VRF and instead
	// needs dynamic-routing-redistribute=nat so northd keeps maintaining the
	// learn table (route_exchange only iterates announced routes otherwise).
	if target.LocalIP.IsValid() {
		mvKey := attachOrigMaintainVrf + target.RouterPort
		if err := ownOption(ctx, s, mvKey, "Logical_Router_Port", target.RouterPort, "dynamic-routing-maintain-vrf", "true"); err != nil {
			return fmt.Errorf("failed to set dynamic-routing-maintain-vrf on router port %s: %w", target.RouterPort, err)
		}
	} else {
		rdKey := attachOrigRedistribute + target.RouterPort
		if err := ownOption(ctx, s, rdKey, "Logical_Router_Port", target.RouterPort, "dynamic-routing-redistribute", "nat"); err != nil {
			return fmt.Errorf("failed to set dynamic-routing-redistribute on router port %s: %w", target.RouterPort, err)
		}
	}

	pnKey := attachOrigPortName + target.RouterPort
	if err := ownOption(ctx, s, pnKey, "Logical_Router_Port", target.RouterPort, "dynamic-routing-port-name", target.PortName); err != nil {
		return fmt.Errorf("failed to set dynamic-routing-port-name on router port %s: %w", target.RouterPort, err)
	}

	return nil
}

// restoreDynamicRouting restores the dynamic-routing plumbing microovn owned.
// The LRP-level options (maintain-vrf, port-name) are always restored for the
// port being detached. The router-level options (dynamic-routing, vrf-id) are
// restored only when no other owned attachment remains on that router, so
// detaching one of several LRPs on a shared router does not break the others.
func restoreDynamicRouting(ctx context.Context, s microTypes.State, router, routerPort string) error {
	// LRP-level options are always owned per-port, so restore + clear them for
	// the port being detached.
	mvKey := attachOrigMaintainVrf + routerPort
	if owned, err := restoreOption(ctx, s, mvKey, "Logical_Router_Port", routerPort, "dynamic-routing-maintain-vrf"); err != nil {
		return err
	} else if owned {
		if err := clearOptionJournal(ctx, s, mvKey); err != nil {
			return err
		}
	}

	rdKey := attachOrigRedistribute + routerPort
	if owned, err := restoreOption(ctx, s, rdKey, "Logical_Router_Port", routerPort, "dynamic-routing-redistribute"); err != nil {
		return err
	} else if owned {
		if err := clearOptionJournal(ctx, s, rdKey); err != nil {
			return err
		}
	}

	pnKey := attachOrigPortName + routerPort
	if owned, err := restoreOption(ctx, s, pnKey, "Logical_Router_Port", routerPort, "dynamic-routing-port-name"); err != nil {
		return err
	} else if owned {
		if err := clearOptionJournal(ctx, s, pnKey); err != nil {
			return err
		}
	}

	// Router-level options are shared across every LRP of the router, so only
	// restore them once the last owned LRP on this router is gone.
	owned, err := ownedAttachPorts(ctx, s)
	if err != nil {
		return err
	}
	for _, other := range owned {
		if other == routerPort {
			continue
		}
		if otherRouter, _, err := resolveTargetRouter(ctx, s, other); err == nil && otherRouter == router {
			return nil
		}
	}

	rKey := attachOrigDynamicRouting + router
	if owned, err := restoreOption(ctx, s, rKey, "Logical_Router", router, "dynamic-routing"); err != nil {
		return err
	} else if owned {
		if err := clearOptionJournal(ctx, s, rKey); err != nil {
			return err
		}
	}

	// dynamic-routing-vrf-id is only owned (journaled) when it was absent, so an
	// owner-set value has no journal entry and is left untouched.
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

// centralSupportsAttach reports whether the central (northd) side is new enough
// to drive attach mode. Attach is anchored on options:dynamic-routing-vrf-id,
// first released in OVN 26.03. It never hard-fails: an unknown/unparseable
// version is treated as unsupported and the caller skips attach with a warning.
//
// Only the central (northd) side is checked: that is the component that may run
// a different OVN in a split deployment (e.g. Sunbeam's separate ovn-central).
// The local chassis always runs the OVN version shipped by this snap, so it is
// guaranteed to be >= 26.03 whenever the snap is.
func centralSupportsAttach(ctx context.Context, s microTypes.State) (bool, string, error) {
	result, err := ovnCmd.SBCtlCluster(ctx, s, ovnCmd.DefaultDBStateWait, "--if-exists", "get", "SB_Global", ".", "options:northd_internal_version")
	if err != nil && !strings.Contains(fmt.Sprintf("%v", err), "no key") {
		return false, "", err
	}
	raw := strings.Trim(strings.TrimSpace(result), "\"")
	major, minor, _, ok := parseNorthdVersion(raw)
	if !ok {
		logger.Warnf("Unable to determine central OVN version from northd_internal_version %q; skipping attach", raw)
		return false, raw, nil
	}
	return major > 26 || (major == 26 && minor >= 3), raw, nil
}

// parseNorthdVersion extracts the leading "<major>.<minor>[.<patch>]" from a
// northd_internal_version string like "26.03.0-...". The patch defaults to 0
// when the string has only two components. It returns ok=false if the version
// can't be parsed.
func parseNorthdVersion(raw string) (major int, minor int, patch int, ok bool) {
	raw = strings.TrimSpace(raw)
	lead, _, _ := strings.Cut(raw, "-")
	parts := strings.Split(lead, ".")
	if len(parts) < 2 {
		return 0, 0, 0, false
	}
	m, err := strconv.Atoi(parts[0])
	if err != nil {
		return 0, 0, 0, false
	}
	n, err := strconv.Atoi(parts[1])
	if err != nil {
		return 0, 0, 0, false
	}
	p := 0
	if len(parts) >= 3 {
		p, err = strconv.Atoi(parts[2])
		if err != nil {
			return 0, 0, 0, false
		}
	}
	return m, n, p, true
}

// supportsSlash31LRP reports whether the central (northd) version handles a
// /31 router port. RFC 3021 /31 support landed on main as 1e738aa7a and was
// backported to branch-26.03 as b17ac57f7, first released in 26.03.3; 26.09.0
// and later also carry it. An older central misclassifies the /31 peer as the
// broadcast address and drops peer-sourced routed traffic, so a /31 uplink on
// such a central is warned about (the BGP/BFD session itself still forms).
func supportsSlash31LRP(raw string) bool {
	major, minor, patch, ok := parseNorthdVersion(raw)
	if !ok {
		return false
	}
	if major > 26 || (major == 26 && minor > 3) {
		return true
	}
	return major == 26 && minor == 3 && patch >= 3
}

// supportsNumberedBridgePeering reports whether the central (northd) version
// handles the learned-route out-of-subnet nexthop that numbered bridge-peering's
// /32 on-link mode depends on. It landed on main as 86b0fdfdfe and was first
// released in 26.03.1; 26.09.0 and later also carry it. An older central drops
// the BGP-learned routes' out-of-subnet nexthop, so numbered (IPv4) peering on
// such a central is skipped with a warning.
func supportsNumberedBridgePeering(raw string) bool {
	major, minor, patch, ok := parseNorthdVersion(raw)
	if !ok {
		return false
	}
	if major > 26 || (major == 26 && minor > 3) {
		return true
	}
	return major == 26 && minor == 3 && patch >= 1
}

// discoverAttachTargets scans the NB for LRPs tagged with BgpAttachMarker and
// resolves them into attach targets. It returns:
//   - targets: resolved local targets (to attach),
//   - tagged: every tagged LRP name (marker present),
//   - foreign: tagged LRPs whose router is pinned to a different chassis,
//   - err: non-nil only if the initial scan failed.
//
// A per-target resolution error is logged and skipped (not fatal), and the LRP
// stays in "tagged", so the reconciler can tell a transient read error apart
// from an affirmative marker removal (gone) or an affirmative chassis move
// (foreign).
func discoverAttachTargets(ctx context.Context, s microTypes.State) (targets []attachTarget, tagged []string, foreign []string, err error) {
	out, err := ovnCmd.NBCtlCluster(ctx, s, ovnCmd.DefaultDBStateWait, "--bare", "--columns=name",
		"find", "Logical_Router_Port", fmt.Sprintf("external_ids:%s=true", BgpAttachMarker))
	if err != nil {
		return nil, nil, nil, err
	}
	tagged = parseOvnFind(out)

	for _, lrp := range tagged {
		router, chassis, err := resolveTargetRouter(ctx, s, lrp)
		if err != nil {
			logger.Warnf("Skipping attach target %q: %v", lrp, err)
			continue
		}
		if chassis != s.Name() {
			logger.Infof("Skipping attach target %q on router %q (pinned to chassis %q)", lrp, router, chassis)
			foreign = append(foreign, lrp)
			continue
		}

		target, err := resolveAttachTarget(ctx, s, lrp, router, chassis)
		if err != nil {
			logger.Warnf("Skipping attach target %q: %v", lrp, err)
			continue
		}
		targets = append(targets, target)
	}
	return targets, tagged, foreign, nil
}

// resolveTargetRouter derives the router owning an LRP and the chassis that
// router is pinned to, without doing the (more expensive) switch lookup.
func resolveTargetRouter(ctx context.Context, s microTypes.State, lrp string) (router string, chassis string, err error) {
	lrpUUIDOut, err := ovnCmd.NBCtlCluster(ctx, s, ovnCmd.DefaultDBStateWait, "--bare", "--columns=_uuid", "find", "Logical_Router_Port", "name="+lrp)
	if err != nil {
		return "", "", err
	}
	lrpUUIDs := parseOvnFind(lrpUUIDOut)
	if len(lrpUUIDs) != 1 {
		return "", "", fmt.Errorf("expected exactly one logical router port %s, found %d", lrp, len(lrpUUIDs))
	}

	routerOut, err := ovnCmd.NBCtlCluster(ctx, s, ovnCmd.DefaultDBStateWait, "--bare", "--columns=name",
		"find", "Logical_Router", fmt.Sprintf("ports{>=}%s", lrpUUIDs[0]))
	if err != nil {
		return "", "", err
	}
	routers := parseOvnFind(routerOut)
	if len(routers) != 1 {
		return "", "", fmt.Errorf("expected exactly one logical router for port %s, found %d", lrp, len(routers))
	}
	router = routers[0]

	chassis, err = nbGetIfExists(ctx, s, "Logical_Router", router, "options:chassis")
	if err != nil {
		return "", "", err
	}
	return router, strings.TrimSpace(chassis), nil
}

// resolveAttachTarget derives the switch for a tagged LRP (whose router and
// chassis are already known) and reads its identity and peers. The switch
// lookup uses the unquoted "ports{>=}<uuid>" set-membership idiom (OVSDB: set
// is a superset of {uuid}, i.e. it contains the port) - note {>=} with a single
// bound, not {<=}, which would mean "subset" and fail once the switch has more
// than one port.
func resolveAttachTarget(ctx context.Context, s microTypes.State, lrp string, router string, chassis string) (attachTarget, error) {
	target := attachTarget{RouterPort: lrp, Router: router, Chassis: chassis}

	// Switch: 2 hops. (1) the linking LSP of type router pointing back at the
	// LRP; (2) the switch whose ports set contains that LSP.
	lspOut, err := ovnCmd.NBCtlCluster(ctx, s, ovnCmd.DefaultDBStateWait, "--bare", "--columns=name,_uuid",
		"find", "Logical_Switch_Port", "type=router", "options:router-port="+lrp)
	if err != nil {
		return target, err
	}
	lspFields := strings.Fields(strings.TrimSpace(lspOut))
	if len(lspFields) != 2 {
		return target, fmt.Errorf("expected exactly one linking LSP for port %s, found %d", lrp, len(lspFields))
	}
	lspName, lspUUID := lspFields[0], lspFields[1]

	swOut, err := ovnCmd.NBCtlCluster(ctx, s, ovnCmd.DefaultDBStateWait, "--bare", "--columns=name",
		"find", "Logical_Switch", fmt.Sprintf("ports{>=}%s", lspUUID))
	if err != nil {
		return target, err
	}
	switches := parseOvnFind(swOut)
	if len(switches) != 1 {
		return target, fmt.Errorf("expected exactly one logical switch for LSP %s, found %d", lspName, len(switches))
	}
	target.Switch = switches[0]

	// MAC (explicit, not auto).
	mac, err := nbGetIfExists(ctx, s, "Logical_Router_Port", lrp, "mac")
	if err != nil {
		return target, err
	}
	target.MAC = strings.ToLower(strings.TrimSpace(mac))

	// Peers.
	peersRaw, err := nbGetIfExists(ctx, s, "Logical_Router_Port", lrp, "external_ids:"+BgpPeersKey)
	if err != nil {
		return target, err
	}
	if peersRaw != "" {
		peers, err := types.ParsePeers(peersRaw)
		if err != nil {
			return target, err
		}
		target.Peers = peers
	}

	// Derive the numbered local prefix from the LRP's `networks`: the redirect port
	// shares IP and MAC with the LRP, so the local address is one of the LRP's
	// own network addresses (not an independent key). Numbered is detected
	// purely from the peer family (an IPv4 peer), and the transit prefix is the
	// LRP network containing those IPv4 peers. No IPv4 peer => unnumbered and
	// `networks` is not read at all (so a malformed networks value can't block
	// an unnumbered attach that never uses it).
	if hasIPv4Peer(target.Peers) {
		networksRaw, err := nbGetIfExists(ctx, s, "Logical_Router_Port", lrp, "networks")
		if err != nil {
			return target, err
		}
		networks, err := parseLrpNetworks(networksRaw)
		if err != nil {
			return target, fmt.Errorf("router port %s has invalid networks %q: %w", lrp, networksRaw, err)
		}
		if prefix, numbered, err := classifyNumbered(networks, target.Peers); err != nil {
			return target, fmt.Errorf("router port %s: %w", lrp, err)
		} else if numbered {
			target.LocalIP = prefix
		}
	}

	// dynamic-routing-port-name is owned by microovn (v2). Numbered uses the
	// opaque per-chassis key; unnumbered uses the speaker internal port itself
	// (see attachUplinkPortName). Computed here so every later step agrees on it.
	target.PortName = attachUplinkPortName(chassis, lrp, !target.LocalIP.IsValid())

	// Learn table (per-router VRF): resolved from the target's router now so a
	// multi-provider deployment can place each provider on its own table. Zero
	// (router pins none) means the chassis-wide default applies.
	if learn, known, err := knownLearnTable(ctx, s, router); err != nil {
		return target, err
	} else if known {
		target.LearnTable = learn
	}

	// Per-target knobs (provider-scoped, read from the LRP's external_ids — the
	// same source the peers marker lives on). Absent = chassis-wide default.
	if raw, err := nbGetIfExists(ctx, s, "Logical_Router_Port", lrp, "external_ids:"+attachAsnKey); err != nil {
		return target, err
	} else if raw = strings.TrimSpace(raw); raw != "" {
		n, err := strconv.ParseUint(raw, 10, 32)
		if err != nil || n == 0 {
			return target, fmt.Errorf("router port %s has invalid %s: %q", lrp, attachAsnKey, raw)
		}
		target.LocalASN = uint32(n)
	}

	if raw, err := nbGetIfExists(ctx, s, "Logical_Router_Port", lrp, "external_ids:"+attachAdvertiseKey); err != nil {
		return target, err
	} else if raw = strings.TrimSpace(raw); raw != "" {
		n, err := strconv.ParseUint(raw, 10, 32)
		if err != nil {
			return target, fmt.Errorf("router port %s has invalid %s: %q", lrp, attachAdvertiseKey, raw)
		}
		target.AdvertiseTable = uint32(n)
	}

	if raw, err := nbGetIfExists(ctx, s, "Logical_Router_Port", lrp, "external_ids:"+attachImportKey); err != nil {
		return target, err
	} else if raw = strings.TrimSpace(raw); raw != "" {
		imp, err := parseImportPolicy(raw)
		if err != nil {
			return target, fmt.Errorf("router port %s has invalid %s: %w", lrp, attachImportKey, err)
		}
		target.ImportPolicy = imp
		target.ImportSet = true
	}

	return target, nil
}

// hasIPv4Peer reports whether any peer address is IPv4 (which makes the uplink
// numbered).
func hasIPv4Peer(peers []types.Peer) bool {
	for _, p := range peers {
		if a, err := netip.ParseAddr(p.Address); err == nil && a.Is4() {
			return true
		}
	}
	return false
}

// parseLrpNetworks parses the `ovn-nbctl get ... networks` output (a bracketed
// list of "ip/prefix" strings, e.g. ["10.0.0.1/31", "fdaa::1/64"]). Empty or
// absent returns an empty slice.
func parseLrpNetworks(raw string) ([]netip.Prefix, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "[]" {
		return nil, nil
	}
	body := raw
	if strings.HasPrefix(body, "[") && strings.HasSuffix(body, "]") {
		body = body[1 : len(body)-1]
	}
	var out []netip.Prefix
	for _, entry := range strings.Split(body, ",") {
		entry = strings.Trim(strings.TrimSpace(entry), "\"")
		if entry == "" {
			continue
		}
		prefix, err := netip.ParsePrefix(entry)
		if err != nil {
			return nil, fmt.Errorf("invalid network prefix %q: %w", entry, err)
		}
		out = append(out, prefix)
	}
	return out, nil
}

// classifyNumbered decides whether an uplink is numbered and derives its local
// transit prefix. An uplink is numbered exactly when at least one peer is IPv4;
// the transit prefix is the (unique) LRP network containing every IPv4 peer. If
// no peer is IPv4 the uplink is unnumbered and the zero prefix is returned.
func classifyNumbered(networks []netip.Prefix, peers []types.Peer) (netip.Prefix, bool, error) {
	var v4 []netip.Addr
	for _, p := range peers {
		a, err := netip.ParseAddr(p.Address)
		if err != nil {
			return netip.Prefix{}, false, fmt.Errorf("peer %q is not a valid address", p.Address)
		}
		if a.Is4() {
			v4 = append(v4, a)
		}
	}
	if len(v4) == 0 {
		return netip.Prefix{}, false, nil
	}
	var matches []netip.Prefix
	for _, n := range networks {
		all := true
		for _, a := range v4 {
			if !n.Contains(a) {
				all = false
				break
			}
		}
		if all {
			matches = append(matches, n)
		}
	}
	switch len(matches) {
	case 0:
		return netip.Prefix{}, false, fmt.Errorf("numbered uplink has IPv4 peers but none are within an LRP network (peers must be within the LRP's `networks`)")
	case 1:
		return matches[0], true, nil
	default:
		return netip.Prefix{}, false, fmt.Errorf("numbered uplink IPv4 peers span multiple LRP networks (%d); put them in a single transit network", len(matches))
	}
}

// effectiveLearnTable returns the VRF table a target's LRP uses: the target's
// own resolved table when its router pins one, otherwise the chassis default.
func effectiveLearnTable(cfg attachConfig, target attachTarget) uint32 {
	if target.LearnTable != 0 {
		return target.LearnTable
	}
	return cfg.LearnTable
}

// effectiveLocalASN returns the BGP local AS a target peers with: the target's
// override when declared, otherwise the chassis-wide default.
func effectiveLocalASN(cfg attachConfig, target attachTarget) uint32 {
	if target.LocalASN != 0 {
		return target.LocalASN
	}
	return cfg.LocalASN
}

// effectiveAdvertiseTable returns the advertise table a target reads its /32s
// from: the target's override when declared, otherwise the chassis-wide table.
func effectiveAdvertiseTable(cfg attachConfig, target attachTarget) uint32 {
	if target.AdvertiseTable != 0 {
		return target.AdvertiseTable
	}
	return cfg.AdvertiseTable
}

// readAttachKnobs reads the chassis-wide knobs from Open_vSwitch external_ids.
func readAttachKnobs(ctx context.Context, s microTypes.State) (routerID string, asn uint32, advertise uint32, imp importPolicy, err error) {
	idStr, err := VsctlGetIfExists(ctx, s, "Open_vSwitch", ".", "external-ids", attachRouterIDKey)
	if err != nil {
		return "", 0, 0, importPolicy{}, err
	}
	routerID = idStr

	asnStr, err := VsctlGetIfExists(ctx, s, "Open_vSwitch", ".", "external-ids", attachAsnKey)
	if err != nil {
		return routerID, 0, 0, importPolicy{}, err
	}
	if asnStr != "" {
		n, err := strconv.ParseUint(asnStr, 10, 32)
		if err != nil {
			return routerID, 0, 0, importPolicy{}, fmt.Errorf("invalid %s: %s", attachAsnKey, asnStr)
		}
		asn = uint32(n)
	}

	advStr, err := VsctlGetIfExists(ctx, s, "Open_vSwitch", ".", "external-ids", attachAdvertiseKey)
	if err != nil {
		return routerID, asn, 0, importPolicy{}, err
	}
	if advStr != "" {
		n, err := strconv.ParseUint(advStr, 10, 32)
		if err != nil {
			return routerID, asn, 0, importPolicy{}, fmt.Errorf("invalid %s: %s", attachAdvertiseKey, advStr)
		}
		advertise = uint32(n)
	}

	impStr, err := VsctlGetIfExists(ctx, s, "Open_vSwitch", ".", "external-ids", attachImportKey)
	if err != nil {
		return routerID, asn, advertise, importPolicy{}, err
	}
	imp, err = parseImportPolicy(impStr)
	if err != nil {
		return routerID, asn, advertise, importPolicy{}, err
	}

	return routerID, asn, advertise, imp, nil
}

// knownLearnTable returns the VRF table id a router already resolves to, and
// whether that id is determinable without microovn allocating one. It is
// read-only (never assigns a table): the id is either the owner-set
// options:dynamic-routing-vrf-id, or — when the owner already enabled dynamic
// routing without a vrf-id — the router's Datapath_Binding.tunnel_key (OVN's
// implicit VRF table id; never assign so as not to churn the VRF). known is
// false when the router has neither, meaning microovn must provision the
// dynamic-routing plumbing and allocate the table itself.
func knownLearnTable(ctx context.Context, s microTypes.State, router string) (uint32, bool, error) {
	raw, err := nbGetIfExists(ctx, s, "Logical_Router", router, "options:dynamic-routing-vrf-id")
	if err != nil {
		return 0, false, err
	}
	raw = strings.TrimSpace(raw)
	if raw != "" {
		n, err := strconv.ParseUint(raw, 10, 32)
		if err != nil || n == 0 {
			return 0, false, fmt.Errorf("router %s has invalid dynamic-routing-vrf-id %q", router, raw)
		}
		return uint32(n), true, nil
	}

	dr, err := nbGetIfExists(ctx, s, "Logical_Router", router, "options:dynamic-routing")
	if err != nil {
		return 0, false, err
	}
	if dr == "true" {
		key, err := datapathTunnelKey(ctx, s, router)
		if err != nil {
			return 0, false, err
		}
		if key == 0 {
			return 0, false, fmt.Errorf("router %s has no Datapath_Binding tunnel_key", router)
		}
		return key, true, nil
	}

	return 0, false, nil
}

// datapathTunnelKey looks up the Datapath_Binding.tunnel_key for a logical
// datapath name (the router) from the Southbound DB. Datapath_Binding's
// external_ids:name holds the logical datapath name (verified against a live
// SB DB); tunnel_key is the id OVN uses as the VRF table id for that router.
func datapathTunnelKey(ctx context.Context, s microTypes.State, datapath string) (uint32, error) {
	out, err := ovnCmd.SBCtlCluster(ctx, s, ovnCmd.DefaultDBStateWait, "--bare", "--columns=tunnel_key",
		"find", "Datapath_Binding", "external_ids:name="+datapath)
	if err != nil {
		return 0, err
	}
	keys := parseOvnFind(out)
	if len(keys) != 1 {
		return 0, fmt.Errorf("expected exactly one Datapath_Binding for %s, found %d", datapath, len(keys))
	}
	n, err := strconv.ParseUint(strings.TrimSpace(keys[0]), 10, 32)
	if err != nil {
		return 0, fmt.Errorf("invalid Datapath_Binding tunnel_key %q for %s: %w", keys[0], datapath, err)
	}
	return uint32(n), nil
}

// validateAttachAddressing validates the resolved peer/addressing state of a
// single attach uplink. It is pure (no NB/OVS/state access), so it runs for
// both new and already-owned targets every reconcile tick — an owner editing or
// adding addressing on a live attachment is caught here rather than bypassing
// the new-target-only preflight.
func validateAttachAddressing(peers []types.Peer, localIP netip.Prefix, localASN uint32) error {
	if len(peers) == 0 {
		return fmt.Errorf("no %s peers", BgpPeersKey)
	}
	for _, p := range peers {
		if p.ASN == 0 || p.ASN == localASN {
			return fmt.Errorf("invalid peer ASN %d", p.ASN)
		}
	}

	numbered := localIP.IsValid()
	if numbered && localIP.Bits() >= 32 {
		return fmt.Errorf("%s is a host route (/32), not a real transit prefix", localIP)
	}
	if numbered && isIPv4NetOrBroadcast(localIP.Addr(), localIP) {
		return fmt.Errorf("local transit address %s is the network/broadcast address of %s", localIP.Addr(), localIP)
	}

	for _, p := range peers {
		peer, err := netip.ParseAddr(p.Address)
		if err != nil {
			return fmt.Errorf("peer %q is not a valid address", p.Address)
		}
		if numbered {
			if !peer.Is4() {
				return fmt.Errorf("numbered uplink requires IPv4 peers, got %q (IPv6 link-local is for unnumbered peering)", p.Address)
			}
			if !localIP.Contains(peer) {
				return fmt.Errorf("peer %s is outside transit prefix %s", peer, localIP)
			}
			if peer == localIP.Addr() {
				return fmt.Errorf("peer %s collides with the local transit address %s", peer, localIP.Addr())
			}
			if isIPv4NetOrBroadcast(peer, localIP) {
				return fmt.Errorf("peer %s is the network/broadcast address of %s", peer, localIP)
			}
		} else {
			if !peer.Is6() || !peer.IsLinkLocalUnicast() {
				return fmt.Errorf("unnumbered uplink requires IPv6 link-local peers, got %q (use an IPv4 peer within the LRP network for numbered peering)", p.Address)
			}
		}
	}
	return nil
}

// isIPv4NetOrBroadcast reports whether addr is the network or directed
// broadcast address of an IPv4 prefix. Only meaningful for prefixes shorter
// than /31 (RFC 3021 /31 has no network/broadcast distinction).
func isIPv4NetOrBroadcast(addr netip.Addr, prefix netip.Prefix) bool {
	if !prefix.IsValid() || !addr.Is4() || prefix.Bits() >= 31 {
		return false
	}
	network := prefix.Masked().Addr().As4()
	asU32 := uint32(network[0])<<24 | uint32(network[1])<<16 | uint32(network[2])<<8 | uint32(network[3])
	hostBits := uint32(32 - prefix.Bits())
	broadcast := asU32 | ((1 << hostBits) - 1)

	a := addr.As4()
	addrU32 := uint32(a[0])<<24 | uint32(a[1])<<16 | uint32(a[2])<<8 | uint32(a[3])
	return addrU32 == asU32 || addrU32 == broadcast
}

// preflightAttach validates a resolved attach target before any mutation.
func preflightAttach(ctx context.Context, s microTypes.State, cfg attachConfig, target attachTarget) error {
	// Router must be pinned to the local chassis.
	chassis, err := nbGetIfExists(ctx, s, "Logical_Router", target.Router, "options:chassis")
	if err != nil {
		return err
	}
	if chassis != s.Name() {
		return fmt.Errorf("router %s is not pinned to local chassis %q", target.Router, s.Name())
	}

	// A router whose learn-table is already determinable (owner-set vrf-id, or an
	// already-enabled dynamic-routing tunnel_key) must resolve to the chassis
	// learn-table selected up front, otherwise the target would silently fly on
	// the wrong VRF. A router with neither adopts the chassis table (microovn
	// provisions it in attachUplink), so it never conflicts here.
	if tLearn, known, err := knownLearnTable(ctx, s, target.Router); err != nil {
		return err
	} else if known && tLearn != effectiveLearnTable(cfg, target) {
		return fmt.Errorf("router %s VRF table %d differs from its resolved learn table %d", target.Router, tLearn, effectiveLearnTable(cfg, target))
	}

	// A custom VRF name is not supported: attach relies on the default
	// ovnvrf<N> naming (getVrfName). Reject an explicit override rather than
	// silently using the wrong device name.
	if vrfName, err := nbGetIfExists(ctx, s, "Logical_Router", target.Router, "options:dynamic-routing-vrf-name"); err != nil {
		return err
	} else if v := strings.TrimSpace(vrfName); v != "" && v != getVrfName(strconv.FormatUint(uint64(effectiveLearnTable(cfg, target)), 10)) {
		return fmt.Errorf("router %s sets dynamic-routing-vrf-name=%q; attach requires the default ovnvrf<N> naming", target.Router, v)
	}

	// The LRP must not already carry a redirect: a genuinely-new target with a
	// pre-existing routing-protocol-redirect is a conflict. (A target that already
	// points at our own LSP is handled by the reconciler, not preflight.)
	redirect, err := nbGetIfExists(ctx, s, "Logical_Router_Port", target.RouterPort, "options:routing-protocol-redirect")
	if err != nil {
		return err
	}
	if r := strings.TrimSpace(redirect); r != "" {
		return fmt.Errorf("router port %s already has routing-protocol-redirect %q", target.RouterPort, r)
	}

	// MAC must be explicit and valid.
	if parsed, err := net.ParseMAC(target.MAC); err != nil || len(parsed) != 6 {
		return fmt.Errorf("router port %s must have an explicit, valid MAC (got %q)", target.RouterPort, target.MAC)
	}

	// The speaker interfaces (the veth pair for numbered, the internal port for
	// unnumbered) and the redirect LSP must not already exist.
	host, ovs := attachInterfaces(target.RouterPort)
	for _, iface := range []string{host, ovs} {
		if _, err := os.Stat("/sys/class/net/" + iface); err == nil {
			return fmt.Errorf("interface %s already exists", iface)
		}
	}
	lsp := attachPortName(s.Name(), target.RouterPort)
	existing, err := ovnCmd.NBCtlCluster(ctx, s, ovnCmd.DefaultDBStateWait, "--bare", "--columns=name", "find", "Logical_Switch_Port", "name="+lsp)
	if err != nil {
		return err
	}
	if strings.TrimSpace(existing) != "" {
		return fmt.Errorf("attachment LSP %s already exists", lsp)
	}

	return nil
}

// attachConverged reports whether an attachment is fully in place: the host
// veth exists and is enslaved to the OVN VRF, the OVS side carries the right
// iface-id, the dynamic-routing-port-mapping entry is present, the LRP
// carries the routing-protocol-redirect to our LSP, and the LRP's
// routing-protocols still names both BGP and BFD. Checking routing-protocols
// means a pre-BFD attachment (or an owner that rewrote the option mid-attach to
// BGP-only) fails convergence and gets re-stamped by attachUplink, so BFD peers
// are not silently left with BFD redirected nowhere. It gates the idempotent
// attachUplink so a drifted or partially-built attachment is repaired.
func attachConverged(ctx context.Context, s microTypes.State, cfg attachConfig, target attachTarget) bool {
	host, ovs := attachInterfaces(target.RouterPort)
	lsp := attachPortName(s.Name(), target.RouterPort)
	vrf := getVrfName(strconv.FormatUint(uint64(effectiveLearnTable(cfg, target)), 10))

	if target.LocalIP.IsValid() {
		// Numbered: the host veth must exist, carry the LRP's MAC, be enslaved to
		// the OVN VRF and carry exactly its local transit CIDR.
		linkOut, err := shared.RunCommand(ctx, "ip", "-d", "link", "show", "dev", host)
		if err != nil || !linkHasMaster(linkOut, vrf) || !linkHasAddress(linkOut, target.MAC) {
			return false
		}
		cidrs, err := ifaceIPv4CIDRs(ctx, host)
		if err != nil || len(cidrs) != 1 || cidrs[0] != target.LocalIP.String() {
			return false
		}
		// The OVS veth side must exist on br-int with our iface-id.
		ifaceID, err := VsctlGetIfExists(ctx, s, "Interface", ovs, "external_ids", "iface-id")
		if err != nil || strings.TrimSpace(ifaceID) != lsp {
			return false
		}
		// maintain-vrf must still be present.
		if mv, err := nbGetIfExists(ctx, s, "Logical_Router_Port", target.RouterPort, "options:dynamic-routing-maintain-vrf"); err != nil || strings.TrimSpace(mv) != "true" {
			return false
		}
	} else {
		// Unnumbered (option-2): the speaker is an OVS internal port carrying the
		// LRP MAC and no IPv4 (not a veth in a VRF).
		linkOut, err := shared.RunCommand(ctx, "ip", "-d", "link", "show", "dev", host)
		if err != nil || !linkHasAddress(linkOut, target.MAC) {
			return false
		}
		cidrs, err := ifaceIPv4CIDRs(ctx, host)
		if err != nil || len(cidrs) != 0 {
			return false
		}
		// The LRP must still send periodic RAs (the source of the LLA).
		if send, err := nbGetIfExists(ctx, s, "Logical_Router_Port", target.RouterPort, "ipv6_ra_configs:send_periodic"); err != nil || strings.TrimSpace(send) != "true" {
			return false
		}
		// The internal port itself must exist on br-int with our iface-id.
		ifaceID, err := VsctlGetIfExists(ctx, s, "Interface", host, "external_ids", "iface-id")
		if err != nil || strings.TrimSpace(ifaceID) != lsp {
			return false
		}
		// distribute=nat must be present (the no-VRF learn-side gate).
		if rd, err := nbGetIfExists(ctx, s, "Logical_Router_Port", target.RouterPort, "options:dynamic-routing-redistribute"); err != nil || !routingProtocolsHas(rd, "nat") {
			return false
		}
	}

	// The dynamic-routing-port-mapping entry must map the port to the speaker.
	mapping, err := VsctlGetIfExists(ctx, s, "Open_vSwitch", ".", "external-ids", "dynamic-routing-port-mapping")
	if err != nil || !mappingContains(mapping, target.PortName, host) {
		return false
	}

	// The LRP must carry the redirect to our LSP.
	redirect, err := nbGetIfExists(ctx, s, "Logical_Router_Port", target.RouterPort, "options:routing-protocol-redirect")
	if err != nil || strings.TrimSpace(redirect) != lsp {
		return false
	}

	// The dynamic-routing plumbing microovn owns (v2) must still be in place. A
	// topology owner that rewrites the router/LRP options (e.g. a Neutron resync
	// or the ovn-bgp plugin touching the router options) can drop it, so drift
	// here fails convergence and is repaired by ownDynamicRouting in attachUplink.
	if dr, err := nbGetIfExists(ctx, s, "Logical_Router", target.Router, "options:dynamic-routing"); err != nil || strings.TrimSpace(dr) != "true" {
		return false
	}
	if pn, err := nbGetIfExists(ctx, s, "Logical_Router_Port", target.RouterPort, "options:dynamic-routing-port-name"); err != nil || strings.TrimSpace(pn) != target.PortName {
		return false
	}

	// The LRP's routing-protocols must name both BGP and BFD: without BFD, OVN
	// would not redirect UDP 3784 to our veth and BFD would never come up,
	// silently losing fast failure detection for a redundant fabric that expects
	// it (a mid-attach rewrite back to BGP-only once BFD is live would also drop
	// the established session). Fail convergence so attachUplink re-stamps it.
	rp, err := nbGetIfExists(ctx, s, "Logical_Router_Port", target.RouterPort, "options:routing-protocols")
	if err != nil || !routingProtocolsHas(rp, "BGP") || !routingProtocolsHas(rp, "BFD") {
		return false
	}

	return true
}

// routingProtocolsHas reports whether a routing-protocols list (a
// comma-separated set like "BGP,BFD", optionally whitespace padded) contains
// proto. A missing/empty list never matches.
func routingProtocolsHas(routingProtocols, proto string) bool {
	for _, p := range strings.Split(routingProtocols, ",") {
		if strings.TrimSpace(p) == proto {
			return true
		}
	}
	return false
}

// linkHasMaster reports whether `ip -d link show` output enslaves a device to
// the named master, using a token match so e.g. ovnvrf10 does not match
// ovnvrf100.
func linkHasMaster(linkOut string, master string) bool {
	fields := strings.Fields(linkOut)
	for i := 0; i+1 < len(fields); i++ {
		if fields[i] == "master" && fields[i+1] == master {
			return true
		}
	}
	return false
}

// ifaceIPv4CIDRs returns the IPv4 "ip/len" addresses currently on an interface
// (a veth, or an OVS bridge for bridge-peering), from `ip -o addr show`. Used
// to detect stale addresses left behind by a numbered<->unnumbered or address
// flip so they can be flushed.
func ifaceIPv4CIDRs(ctx context.Context, iface string) ([]string, error) {
	out, err := shared.RunCommand(ctx, "ip", "-o", "addr", "show", "dev", iface)
	if err != nil {
		return nil, err
	}
	var cidrs []string
	fields := strings.Fields(out)
	for i := 0; i+1 < len(fields); i++ {
		if fields[i] == "inet" {
			cidrs = append(cidrs, fields[i+1])
		}
	}
	return cidrs, nil
}

// linkHasAddress reports whether `ip -d link show` output shows the given MAC.
func linkHasAddress(linkOut string, mac string) bool {
	fields := strings.Fields(linkOut)
	for i := 0; i+1 < len(fields); i++ {
		if fields[i] == "link/ether" && fields[i+1] == mac {
			return true
		}
	}
	return false
}

// mappingContains reports whether the comma-separated dynamic-routing-port-mapping
// value contains an exact "key=value" entry.
func mappingContains(mapping string, key string, value string) bool {
	for _, m := range strings.Split(mapping, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(m), "=")
		if ok && k == key && v == value {
			return true
		}
	}
	return false
}

// attachUplink creates the veth pair, binds the host side to the OVN VRF, adds
// the ovs side to br-int, and wires the redirect on the target LRP. It is
// idempotent: if the attachment is already fully present it returns nil, and if
// a previous attempt failed part-way it repairs the missing pieces.
// verifyUnnumberedLocalnet ensures the provider-localnet prerequisites for the
// unnumbered internal-port attach are present and fails loudly (rather than
// silently dropping ToR traffic) when they are not. Each localnet LSP on the
// target's switch must carry options:localnet_learn_fdb=true (so OVN learns the
// ToR MAC and ND/SYN-ACK return traffic egresses) and addresses=unknown (so
// multicast floods to it). Without localnet_learn_fdb the session itself still
// establishes but the return traffic is flood-dropped.
// reconcileUnnumberedLocalnet owns the provider-localnet options the unnumbered
// internal-port redirect needs and fails loudly when the owner's datapath shape
// is wrong. It sets options:localnet_learn_fdb=true (journaled + restored on
// detach, like the LRP plumbing) so OVN learns the ToR MAC and return traffic
// egresses, and requires addresses=unknown so multicast floods to the localnet
// (that one is a top-level column, already the Neutron default, so it is checked
// rather than owned).
func reconcileUnnumberedLocalnet(ctx context.Context, s microTypes.State, sw string) error {
	localnets, err := resolveSwitchLspsOfType(ctx, s, sw, "localnet")
	if err != nil {
		return err
	}
	if len(localnets) == 0 {
		return fmt.Errorf("switch %s has no provider localnet LSP (unnumbered redirect requires one)", sw)
	}
	for _, lsp := range localnets {
		if err := ownOption(ctx, s, attachOrigLearnFdb+lsp, "Logical_Switch_Port", lsp, "localnet_learn_fdb", "true"); err != nil {
			return fmt.Errorf("failed to set localnet_learn_fdb on provider localnet %s: %w", lsp, err)
		}
		addrs, err := nbGetIfExists(ctx, s, "Logical_Switch_Port", lsp, "addresses")
		if err != nil {
			return err
		}
		if !strings.Contains(addrs, "unknown") {
			return fmt.Errorf("provider localnet %s on switch %s must have addresses=unknown for unnumbered redirect", lsp, sw)
		}
	}
	return nil
}

// restoreUnnumberedLocalnet restores the localnet_learn_fdb option MicroOVN owned
// on a switch's provider localnet LSPs, for the detach path.
func restoreUnnumberedLocalnet(ctx context.Context, s microTypes.State, sw string) error {
	localnets, err := resolveSwitchLspsOfType(ctx, s, sw, "localnet")
	if err != nil {
		return err
	}
	for _, lsp := range localnets {
		key := attachOrigLearnFdb + lsp
		if owned, err := restoreOption(ctx, s, key, "Logical_Switch_Port", lsp, "localnet_learn_fdb"); err != nil {
			return err
		} else if owned {
			if err := clearOptionJournal(ctx, s, key); err != nil {
				return err
			}
		}
	}
	return nil
}

func attachUplink(ctx context.Context, s microTypes.State, cfg attachConfig, target attachTarget) error {
	host, ovs := attachInterfaces(target.RouterPort)
	lsp := attachPortName(s.Name(), target.RouterPort)
	vrf := getVrfName(strconv.FormatUint(uint64(effectiveLearnTable(cfg, target)), 10))

	// Already converged? Return early so the steady-state tick doesn't churn
	// subprocess calls, but still repair a partial attach from an earlier tick.
	if attachConverged(ctx, s, cfg, target) {
		return nil
	}

	// Record ownership in the local journal FIRST. If any later step fails (VRF
	// not ready, add-port, mapping, NB commit), the LRP is still journaled, so
	// the next tick re-runs this idempotently instead of wedging.
	if err := addOwnedPort(ctx, s, target.RouterPort); err != nil {
		return err
	}

	// Own the dynamic-routing plumbing (v2): dynamic-routing=true, the learn-table
	// vrf-id (when absent), maintain-vrf (numbered) or redistribute=nat
	// (unnumbered), and the computed port-name. Journaling is idempotent, so a
	// half-done attach that is retried never overwrites the owner's originals.
	if err := ownDynamicRouting(ctx, s, cfg, target); err != nil {
		return err
	}

	brInt, err := getOvnIntegrationBridge(ctx, s)
	if err != nil {
		return err
	}

	if target.LocalIP.IsValid() {
		// Numbered: the speaker is a veth pair enslaved to the OVN VRF (the VRF
		// is owned by OVN, so wait for it rather than creating a competing one).
		if _, err := shared.RunCommand(ctx, "ip", "link", "show", "dev", vrf); err != nil {
			return fmt.Errorf("OVN VRF %s not ready: %w", vrf, err)
		}
		// Create the veth pair if absent.
		if _, err := shared.RunCommand(ctx, "ip", "link", "show", "dev", host); err != nil {
			if _, err := shared.RunCommand(ctx, "ip", "link", "add", host, "type", "veth", "peer", "name", ovs); err != nil {
				return err
			}
		}
		for _, args := range [][]string{
			{"link", "set", "dev", host, "address", target.MAC},
			{"link", "set", "dev", host, "master", vrf},
			{"link", "set", "dev", host, "up"},
			{"link", "set", "dev", ovs, "up"},
		} {
			if _, err := shared.RunCommand(ctx, "ip", args...); err != nil {
				return err
			}
		}

		// A numbered uplink gets exactly its local transit CIDR on the veth (the
		// kernel derives the connected route to the transit prefix, making the
		// IPv4 peer directly reachable); any other IPv4 (a previous address or
		// an unnumbered->numbered flip) is flushed. Converge-on-change, not
		// add-only, so a mode/address flip never leaves a stale address.
		want := target.LocalIP.String()
		cidrs, err := ifaceIPv4CIDRs(ctx, host)
		if err != nil {
			return err
		}
		haveWant := false
		for _, c := range cidrs {
			if c == want {
				haveWant = true
				continue
			}
			if _, err := shared.RunCommand(ctx, "ip", "addr", "del", c, "dev", host); err != nil {
				return fmt.Errorf("failed to remove stale address %s from %s: %w", c, host, err)
			}
		}
		if !haveWant {
			if _, err := shared.RunCommand(ctx, "ip", "addr", "add", want, "dev", host); err != nil {
				return fmt.Errorf("failed to add %s to %s: %w", want, host, err)
			}
		}

		if _, err := ovnCmd.VSCtl(ctx, s,
			"--may-exist", "add-port", brInt, ovs,
			"--", "set", "Interface", ovs,
			"external_ids:iface-id="+lsp,
		); err != nil {
			return err
		}
	} else {
		// Unnumbered (option-2): a single OVS internal port on the integration
		// bridge, no veth pair and no VRF.
		if err := reconcileUnnumberedLocalnet(ctx, s, target.Switch); err != nil {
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
		// link-local, which is BIRD's strict-bind source address. Flush any
		// kernel auto-generated (possibly tentative) link-local, then pin ours
		// explicitly with nodad so it is present and non-tentative.
		for _, args := range [][]string{
			{"link", "set", "dev", host, "address", target.MAC},
			{"link", "set", "dev", host, "up"},
		} {
			if _, err := shared.RunCommand(ctx, "ip", args...); err != nil {
				return err
			}
		}
		lla, err := linkLocalFromMAC(target.MAC)
		if err != nil {
			return err
		}
		if _, err := shared.RunCommand(ctx, "ip", "-6", "addr", "flush", "dev", host, "scope", "link"); err != nil {
			return fmt.Errorf("failed to flush link-local on %s: %w", host, err)
		}
		if _, err := shared.RunCommand(ctx, "ip", "-6", "addr", "add", lla+"/64", "dev", host, "nodad"); err != nil {
			return fmt.Errorf("failed to pin link-local %s on %s: %w", lla, host, err)
		}
	}

	if err := updatePortMapping(ctx, s, target.PortName, host); err != nil {
		return err
	}

	// Remember the owner's pre-attach routing-protocols/RA values (idempotent) and
	// set routing-protocols to BGP,BFD while attached (mirroring the managed path
	// in redirect.go) so OVN redirects both BGP and BFD to our veth. BIRD listens
	// for BFD passively (attachBirdConfig), so BFD is only used when the peer has
	// it configured; peers that do not speak BFD are unaffected. On detach the
	// owner's original value is restored rather than deleted. If the snapshot
	// failed we must NOT stamp routing-protocols (or the redirect depends on it):
	// detach would otherwise have no record and would remove the owner's real
	// value. Fail the attach; the reconciler retries on the next tick.
	if err := recordOriginalOptions(ctx, s, target.RouterPort); err != nil {
		return fmt.Errorf("failed to snapshot owner's pre-attach options for %s: %w", target.RouterPort, err)
	}

	// LRP set is conditional: an unnumbered uplink asks the LRP to send
	// periodic RAs so the host veth acquires a link-local address (mirrors the
	// managed path in redirect.go); a numbered uplink has an explicit static
	// IPv4 on the veth and needs no RA.
	lrpSet := []string{
		"options:routing-protocols=BGP,BFD",
		"options:routing-protocol-redirect=" + lsp,
	}
	if !target.LocalIP.IsValid() {
		lrpSet = append(lrpSet,
			"ipv6_ra_configs:send_periodic=true",
			"ipv6_ra_configs:address_mode=slaac",
			"ipv6_ra_configs:max_interval=4",
			"ipv6_ra_configs:min_interval=3",
		)
	}

	args := []string{
		"--may-exist", "lsp-add", target.Switch, lsp,
		"--", "lsp-set-addresses", lsp, "unknown",
		"--", "set", "Logical_Router_Port", target.RouterPort,
	}
	args = append(args, lrpSet...)
	if _, err = ovnCmd.NBCtlCluster(ctx, s, ovnCmd.DefaultDBStateWait, args...); err != nil {
		return err
	}

	return nil
}

// detachPort removes the resources created for a single attachment. Ownership
// is established by the caller (the LRP was in the local journal), and the
// veth/LSP/redirect/port-name are deterministic, so removal is by name with
// --if-exists rather than by an external_ids ownership tag.
func detachPort(ctx context.Context, s microTypes.State, routerPort string) error {
	host, ovs := attachInterfaces(routerPort)
	lsp := attachPortName(s.Name(), routerPort)

	// The unnumbered uplink is an OVS internal port (not a veth pair), so it
	// uses the speaker interface name as the mapping key and is torn down with
	// del-port rather than `ip link delete`. Detect by interface type.
	unnumbered := false
	if ifaceType, _ := VsctlGetIfExists(ctx, s, "Interface", host, "type", ""); strings.TrimSpace(ifaceType) == "internal" {
		unnumbered = true
	}
	portName := attachUplinkPortName(s.Name(), routerPort, unnumbered)

	// The router owning this port is needed to restore the router-level
	// dynamic-routing options once the last owned LRP on it is gone. If the
	// owner already deleted the router/port, there is nothing to restore at the
	// router level; proceed with the resource teardown (best-effort).
	router, _, routerErr := resolveTargetRouter(ctx, s, routerPort)
	if routerErr != nil {
		router = ""
	}

	// Remove our redirect option if it still points at our LSP (or is unset),
	// then restore the owner's routing-protocols and ipv6_ra_configs originals.
	redirect, err := nbGetIfExists(ctx, s, "Logical_Router_Port", routerPort, "options:routing-protocol-redirect")
	if err != nil {
		return err
	}
	if redirect == "" || strings.TrimSpace(redirect) == lsp {
		if _, err := ovnCmd.NBCtlCluster(ctx, s, ovnCmd.DefaultDBStateWait,
			"--if-exists", "remove", "Logical_Router_Port", routerPort, "options", "routing-protocol-redirect",
		); err != nil {
			return err
		}
	}
	if err := restoreOriginalOptions(ctx, s, routerPort); err != nil {
		return err
	}

	// Remove the redirect LSP.
	if _, err := ovnCmd.NBCtlCluster(ctx, s, ovnCmd.DefaultDBStateWait, "--if-exists", "lsp-del", lsp); err != nil {
		return err
	}

	if unnumbered {
		// The internal port is the OVS interface itself.
		if _, err := ovnCmd.VSCtl(ctx, s, "--if-exists", "del-port", host); err != nil {
			return err
		}
	} else {
		// Remove the ovs veth side and the host veth.
		if _, err := ovnCmd.VSCtl(ctx, s, "--if-exists", "del-port", ovs); err != nil {
			return err
		}
		if _, err := os.Stat("/sys/class/net/" + host); err == nil {
			if _, err := shared.RunCommand(ctx, "ip", "link", "delete", host); err != nil {
				return err
			}
		}
	}

	// The unnumbered redirect also owned localnet_learn_fdb on the anchor's
	// provider localnet; restore it (best-effort — the owner may already have
	// torn the topology down).
	if unnumbered {
		if sw, err := resolveLRPSwitch(ctx, s, routerPort); err == nil {
			if err := restoreUnnumberedLocalnet(ctx, s, sw); err != nil {
				logger.Warnf("Failed to restore localnet_learn_fdb on %s: %v", sw, err)
			}
		} else {
			logger.Warnf("Failed to resolve anchor switch for %s during unnumbered detach: %v", routerPort, err)
		}
	}

	// Restore the dynamic-routing-port-mapping entry and drop the owned-port
	// journal entry. Only once the whole detach has succeeded do we clear the
	// original-options journal: if any earlier step failed transiently, the port
	// stays owned and the reconciler's retry re-runs restoreOriginalOptions with
	// the journal still intact (idempotent) rather than mis-deleting the values
	// it just restored.
	if err := updatePortMapping(ctx, s, portName, ""); err != nil {
		return err
	}
	if err := removeOwnedPort(ctx, s, routerPort); err != nil {
		return err
	}

	// Restore the dynamic-routing plumbing microovn owned (LRP options always;
	// router options only when no other owned LRP remains on that router), then
	// clear the routing-protocols/RA original-options journal.
	if routerErr == nil {
		if err := restoreDynamicRouting(ctx, s, router, routerPort); err != nil {
			return err
		}
	}
	return clearOriginalOptions(ctx, s, routerPort)
}

// updatePortMapping adds/removes a single key from the
// external_ids:dynamic-routing-port-mapping on Open_vSwitch, preserving all
// unrelated entries.
func updatePortMapping(ctx context.Context, s microTypes.State, key, value string) error {
	old, err := VsctlGetIfExists(ctx, s, "Open_vSwitch", ".", "external-ids", "dynamic-routing-port-mapping")
	if err != nil {
		return err
	}

	var mappings []string
	for _, m := range strings.Split(old, ",") {
		m = strings.TrimSpace(m)
		if m == "" {
			continue
		}
		k, _, ok := strings.Cut(m, "=")
		if !ok || k != key {
			mappings = append(mappings, m)
		}
	}
	if value != "" {
		mappings = append(mappings, key+"="+value)
	}

	if len(mappings) == 0 {
		_, err = ovnCmd.VSCtl(ctx, s, "remove", "Open_vSwitch", ".", "external_ids", "dynamic-routing-port-mapping")
		return err
	}
	_, err = ovnCmd.VSCtl(ctx, s, "set", "Open_vSwitch", ".", "external_ids:dynamic-routing-port-mapping="+strings.Join(mappings, ","))
	return err
}

// attachBirdConfig renders the BIRD configuration for attach mode. It uses the
// advertise-table kernel protocol (learning /32 originations shipped by the
// topology owner), a pipe of defaults into a learned table, and an egress
// kernel protocol writing into the OVN VRF (learn-table). Only /32 host routes
// from the advertisement protocol are exported to peers, with the kernel route
// metric preserved as BGP MED. BFD is wired in the same passive way as the
// managed path: a global strict-bind BFD socket plus per-neighbor "passive yes",
// so BFD is only used when the peer has it configured.
//
// When advertise-table == learn-table (the default), the two kernel protocols
// would share one kernel table, and BIRD allows only one kernel syncer per
// table — the second would wedge in "start" and never install the default route
// into the VRF. In that case the render collapses to a single kernel protocol
// that both learns the owner-produced /32s (for advertisement) and exports the
// BGP-imported routes into the VRF, with no pipe or secondary "learned" table.
// attachBirdConfig renders the BIRD configuration for attach mode alone. It is
// the attach-only slice of renderBirdConfig (which also composes the
// bridge-peering render when both are active).
func attachBirdConfig(cfg attachConfig) string {
	return renderBirdConfig(&cfg, nil)
}

// attachMultiProvider reports whether the attach render must use the
// per-provider path: any target resolves to a non-default learn table (its
// router pins its own dynamic-routing-vrf-id) or a non-chassis advertise
// table. The default single-VRF render otherwise handles any number of targets
// that all ride the chassis learn/advertise tables.
func attachMultiProvider(cfg attachConfig) bool {
	for _, t := range cfg.Targets {
		if effectiveLearnTable(cfg, t) != cfg.LearnTable || effectiveAdvertiseTable(cfg, t) != cfg.AdvertiseTable {
			return true
		}
	}
	return false
}

// validateMultiProviderTargets ensures a multi-provider attach pins distinct
// learn AND advertise tables per provider. Each provider's BIRD sessions live
// in their own routing table, and BIRD allows only one kernel syncer per kernel
// table, so two providers sharing a learn table (two egress protos on one table)
// or an advertise table (two advertisements protos on one table) would produce
// an invalid BIRD config.
func validateMultiProviderTargets(cfg attachConfig) error {
	learn := map[uint32]string{}
	adv := map[uint32]string{}
	for _, t := range cfg.Targets {
		l := effectiveLearnTable(cfg, t)
		if prev, ok := learn[l]; ok && prev != t.RouterPort {
			return fmt.Errorf("%s and %s both resolve to learn table %d; multi-provider attach needs a distinct learn table per provider", prev, t.RouterPort, l)
		}
		learn[l] = t.RouterPort

		a := effectiveAdvertiseTable(cfg, t)
		if prev, ok := adv[a]; ok && prev != t.RouterPort {
			return fmt.Errorf("%s and %s both resolve to advertise table %d; multi-provider attach needs a distinct advertise table per provider", prev, t.RouterPort, a)
		}
		adv[a] = t.RouterPort
	}
	return nil
}

// resolvedAttach is a single attach target with its effective per-provider
// render values (learn table, advertise table, ASN and import/pipe filters).
type resolvedAttach struct {
	target     attachTarget
	learn      uint32
	advertise  uint32
	asn        uint32
	importLine string
	pipeFilter string
}

// resolveAttach flattens the attach config into per-target effective values.
func resolveAttach(cfg attachConfig) []resolvedAttach {
	out := make([]resolvedAttach, 0, len(cfg.Targets))
	for _, t := range cfg.Targets {
		r := resolvedAttach{
			target:    t,
			learn:     effectiveLearnTable(cfg, t),
			advertise: effectiveAdvertiseTable(cfg, t),
			asn:       effectiveLocalASN(cfg, t),
		}
		imp := cfg.ImportPolicy
		if t.ImportSet {
			imp = t.ImportPolicy
		}
		r.importLine = imp.importLine()
		r.pipeFilter = imp.pipeExportFilter()
		out = append(out, r)
	}
	return out
}

// renderAttachMulti renders the BIRD configuration for multi-provider attach:
// every provider is its own OVN logical router with its own learn table (VRF)
// and advertise table. Because all providers are IPv4, BIRD's shared master4
// would conflate their learned routes (one winning default would be egressed
// into every provider's VRF), so each provider gets its own BIRD routing table
// ("attach_N": its BGP sessions import into it and its advertisements kernel
// protocol learns the provider's /32s into it), and a per-provider pipe+egress
// moves RTS_BGP routes into that provider's learn table. A provider whose
// advertise table equals its learn table collapses to a single kernel protocol
// (BIRD allows only one kernel syncer per kernel table). It is mutually
// exclusive with bridge-peering (the reconciler enforces one datapath), so this
// render does not compose the bridge block.
func renderAttachMulti(cfg attachConfig) string {
	var b strings.Builder

	fmt.Fprintf(&b, "# Generated by microovn attach mode.\nlog syslog all;\nrouter id %s;\nprotocol device {}\n", cfg.RouterID)
	b.WriteString("protocol bfd {\n strict bind yes;\n")
	if cfg.Underlay != nil {
		b.WriteString(underlayBfdInterfaces(*cfg.Underlay))
	}
	b.WriteString("}\n")

	resolved := resolveAttach(cfg)
	for i, r := range resolved {
		collapsed := r.advertise != 0 && r.advertise == r.learn
		fmt.Fprintf(&b, "ipv4 table attach_%d;\n", i)
		if !collapsed {
			fmt.Fprintf(&b, "ipv4 table attach_%d_learned;\n", i)
		}

		if collapsed {
			fmt.Fprintf(&b, `protocol kernel advertisements_%d {
 kernel table %d;
 learn;
 ipv4 {
  table attach_%d;
  import filter { if net.len = 32 then accept; reject; };
  export filter { %s };
 };
}
`, i, r.advertise, i, r.pipeFilter)
			continue
		}

		fmt.Fprintf(&b, `protocol kernel advertisements_%d {
 kernel table %d;
 learn;
 ipv4 {
  table attach_%d;
  import filter { if net.len = 32 then accept; reject; };
  export none;
 };
}
`, i, r.advertise, i)
		fmt.Fprintf(&b, `protocol pipe to_ovn_%d {
 table attach_%d;
 peer table attach_%d_learned;
 import none;
 export filter { %s };
}
protocol kernel egress_%d {
 kernel table %d;
 ipv4 { table attach_%d_learned; import none; export all; };
}
`, i, i, i, r.pipeFilter, i, r.learn, i)
	}

	for i, r := range resolved {
		vrf := getVrfName(strconv.FormatUint(uint64(r.learn), 10))
		host, _ := attachInterfaces(r.target.RouterPort)
		for j, p := range r.target.Peers {
			if r.target.LocalIP.IsValid() {
				fmt.Fprintf(&b, `protocol bgp uplink_%d_peer_%d {
 vrf "%s";
 local as %d;
 local %s;
 neighbor %s as %d;
 ipv4 {
  table attach_%d;
  next hop self;
  %s
  export filter {
   if proto = "advertisements_%d" && net.len = 32 && defined(krt_metric) then {
    bgp_med = krt_metric;
    accept;
   }
   reject;
  };
 };
 bfd { passive yes; };
}
`, i, j, vrf, r.asn, r.target.LocalIP.Addr(), p.Address, p.ASN, i, r.importLine, i)
				continue
			}
			fmt.Fprintf(&b, `protocol bgp uplink_%d_peer_%d {
 interface "%s";
 local as %d;
 neighbor %s as %d;
 ipv4 {
  table attach_%d;
  extended next hop on;
  require extended next hop on;
  next hop self ebgp;
  %s
  export filter {
   if proto = "advertisements_%d" && net.len = 32 && defined(krt_metric) then {
    bgp_med = krt_metric;
    accept;
   }
   reject;
  };
 };
 bfd { passive yes; };
}
`, i, j, host, r.asn, p.Address, p.ASN, i, r.importLine, i)
		}
	}

	if cfg.Underlay != nil {
		b.WriteString(underlayComposeBlock(*cfg.Underlay))
	}

	return b.String()
}

// renderBirdConfig renders the composed BIRD configuration for the node,
// unifying the attach render and the bridge-peering render into one daemon:
//
//   - one shared header (log/router-id/device/bfd);
//   - one shared advertisements kernel protocol reading /32s from the
//     chassis-wide advertise table (the export side depends on whether the
//     advertise table collapses into an attach or bridge learn table);
//   - the attach learn side (pipe + egress into the OVN VRF) when attach is
//     active and its learn table differs from the advertise table;
//   - the bridge-peering learn kernel protocol (publishing RTS_BGP routes into
//     the owner's learn table) when bridge-peering is active and its learn
//     table differs from the advertise table;
//   - the per-target BGP sessions of both families with globally-unique upling
//     indices (attach first, then bridge), plus the optional underlay block.
//
// attach and bridge are both optional; at least one is set by the reconciler.
func renderBirdConfig(attach *attachConfig, bridge *bridgeConfig) string {
	if attach != nil && attachMultiProvider(*attach) {
		return renderAttachMulti(*attach)
	}

	var b strings.Builder

	var routerID string
	var localASN uint32
	var advertise uint32
	var importPolicy importPolicy
	var underlay *UnderlayConfig
	var attachLearn, bridgeLearn uint32

	if attach != nil {
		routerID = attach.RouterID
		localASN = attach.LocalASN
		advertise = attach.AdvertiseTable
		importPolicy = attach.ImportPolicy
		underlay = attach.Underlay
		attachLearn = attach.LearnTable
	}
	if bridge != nil {
		if routerID == "" {
			routerID = bridge.RouterID
		}
		if localASN == 0 {
			localASN = bridge.LocalASN
		}
		if advertise == 0 {
			advertise = bridge.AdvertiseTable
		}
		if bridge.Underlay != nil {
			underlay = bridge.Underlay
		}
		bridgeLearn = bridge.LearnTable
	}
	// The import policy is shared across both families (a single chassis-wide
	// knob); when only bridge is active, its config carries it.
	if bridge != nil && attach == nil {
		importPolicy = bridge.ImportPolicy
	}

	importLine := importPolicy.importLine()
	pipeFilter := importPolicy.pipeExportFilter()
	vrfName := getVrfName(strconv.FormatUint(uint64(attachLearn), 10))

	fmt.Fprintf(&b, "# Generated by microovn attach mode.\nlog syslog all;\nrouter id %s;\nprotocol device {}\n", routerID)
	b.WriteString("protocol bfd {\n strict bind yes;\n")
	if underlay != nil {
		b.WriteString(underlayBfdInterfaces(*underlay))
	}
	b.WriteString("}\n")

	// Shared advertisements kernel protocol. The import is always the /32s the
	// topology owner ships into the advertise table. The export collapses when
	// the advertise table equals a learn table (attach's pipe filter, or
	// bridge-peering's RTS_BGP filter); otherwise it exports nothing.
	var advExport string
	switch {
	case advertise != 0 && attachLearn != 0 && advertise == attachLearn:
		advExport = pipeFilter
	case advertise != 0 && bridgeLearn != 0 && advertise == bridgeLearn:
		advExport = bridgeLearnFilter
	default:
		advExport = ""
	}
	if advExport != "" {
		fmt.Fprintf(&b, `protocol kernel advertisements {
 kernel table %d;
 learn;
 ipv4 {
  import filter { if net.len = 32 then accept; reject; };
  export filter { %s };
 };
}
`, advertise, advExport)
	} else {
		fmt.Fprintf(&b, `protocol kernel advertisements {
 kernel table %d;
 learn;
 ipv4 { import filter { if net.len = 32 then accept; reject; }; export none; };
}
`, advertise)
	}

	// Attach learn side: pipe + egress into the OVN VRF (skipped when the
	// advertise table already collapsed into the attach learn table).
	if attachLearn != 0 && advertise != attachLearn {
		fmt.Fprintf(&b, `ipv4 table learned;
protocol pipe to_ovn {
 table master4;
 peer table learned;
 import none;
 export filter { %s };
}
protocol kernel egress {
 kernel table %d;
 ipv4 { table learned; import none; export all; };
}
`, pipeFilter, attachLearn)
	}

	// Bridge-peering learn side: a pipe + egress pair publishing RTS_BGP routes
	// into the owner's learn table, mirroring the attach pipe/egress so the
	// egress kernel protocol lives on its own BIRD table (BIRD allows only one
	// kernel syncer per BIRD table; the shared advertisements protocol already
	// sits on master4). Skipped when collapsed into the advertise table.
	if bridgeLearn != 0 && advertise != bridgeLearn {
		fmt.Fprintf(&b, `ipv4 table bridge_learned;
protocol pipe to_ovn_bridge {
 table master4;
 peer table bridge_learned;
 import none;
 export filter { %s };
}
protocol kernel bridge_learn {
 kernel table %d;
 ipv4 { table bridge_learned; import none; export all; };
}
`, bridgeLearnFilter, bridgeLearn)
	}

	// Attach BGP sessions (indices 0..N-1).
	if attach != nil {
		for i, target := range attach.Targets {
			host, _ := attachInterfaces(target.RouterPort)
			for j, p := range target.Peers {
				if target.LocalIP.IsValid() {
					fmt.Fprintf(&b, `protocol bgp uplink_%d_peer_%d {
 vrf "%s";
 local as %d;
 local %s;
 neighbor %s as %d;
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
`, i, j, vrfName, localASN, target.LocalIP.Addr(), p.Address, p.ASN, importLine)
					continue
				}
				fmt.Fprintf(&b, `protocol bgp uplink_%d_peer_%d {
 interface "%s";
 local as %d;
 neighbor %s as %d;
 ipv4 {
  extended next hop on;
  require extended next hop on;
  next hop self ebgp;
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
`, i, j, host, localASN, p.Address, p.ASN, importLine)
			}
		}
	}

	// Bridge-peering BGP sessions (indices offset after the attach targets). A
	// numbered target renders one session per declared peer; an unnumbered
	// (discover or link-local) target renders a passive internal-port BGP block
	// that accepts the ToR it discovers. Per-VLAN ASN/import-filter/advertise-table
	// overrides are honoured per target; router-id stays chassis-global.
	if bridge != nil {
		offset := 0
		if attach != nil {
			offset = len(attach.Targets)
		}
		b.WriteString(bridgeOverrideAdvertisements(bridge.Targets, advertise))
		for i, target := range bridge.Targets {
			targetASN := localASN
			if target.LocalASN != 0 {
				targetASN = target.LocalASN
			}
			targetImport := importLine
			if target.ImportSet {
				targetImport = target.ImportPolicy.importLine()
			}
			advProto := bridgeAdvertiseProto(target, advertise)
			if isUnnumberedBridgeTarget(target) {
				fmt.Fprintf(&b, "%s\n", bridgeRedirectBlock(offset+i, target, targetASN, targetImport, advProto))
				continue
			}
			for j, p := range target.Peers {
				fmt.Fprintf(&b, "%s\n", bridgeBgpBlock(offset+i, j, targetASN, targetImport, advProto, target, p))
			}
		}
	}

	// Hybrid: compose the structured underlay underneath. The singletons are
	// emitted once above; the underlay contributes only its per-uplink BGP
	// sessions (and its BFD interfaces, merged into the shared bfd protocol).
	if underlay != nil {
		b.WriteString(underlayComposeBlock(*underlay))
	}

	return b.String()
}

// writeBirdConfig renders the composed attach+bridge-peering BIRD config and
// applies it. Either (or both) of attach and bridge may be set.
func writeBirdConfig(ctx context.Context, attach *attachConfig, bridge *bridgeConfig) error {
	return applyBirdConfig(ctx, renderBirdConfig(attach, bridge))
}

// resetBirdConfig restores BIRD's default configuration, used by the
// full-teardown path so a stopped daemon is not left with a config that
// references removed veths. On a hybrid node with a persisted underlay, it
// instead re-renders the underlay-only config so a stopped attach leaves the
// underlay session rather than the seed default.
func resetBirdConfig(ctx context.Context) error {
	if uc, ok, err := readUnderlayConfig(); err != nil {
		return err
	} else if ok {
		if err := os.WriteFile(paths.BirdConfigFile(), []byte(renderUnderlay(uc)), 0644); err != nil {
			return fmt.Errorf("failed to write underlay Bird config: %w", err)
		}
		return nil
	}
	if _, err := shared.RunCommand(ctx, "cp", paths.BirdDefaultConfig(), paths.BirdConfigFile()); err != nil {
		return fmt.Errorf("failed to reset Bird config: %w", err)
	}
	return nil
}

// birdConfigIsAttach reports whether the on-disk BIRD config was generated by
// attach mode. It is used to decide whether to tear BIRD down once there are no
// local attach targets left, even if the last teardown attempt failed on a
// previous tick.
func birdConfigIsAttach() bool {
	data, err := os.ReadFile(paths.BirdConfigFile())
	return err == nil && strings.Contains(string(data), "# Generated by microovn attach mode.")
}

// applyBirdConfig validates the given BIRD config with `bird -p`, writes it to
// the running config location, starts BIRD and reloads it via birdc (retrying
// briefly for the control socket to come up). It is used by attach mode,
// `microovn setup bird` and the standalone `microovn enable bird` path; it is
// daemon-free and takes no microcluster state.
func applyBirdConfig(ctx context.Context, content string) error {
	// Serialise access to the shared BIRD config file + candidate across the
	// reconciler, setup bird and the managed path.
	birdConfigMu.Lock()
	defer birdConfigMu.Unlock()

	// Skip the whole apply if the running config is already identical AND BIRD
	// is actually up: re-running bird -p + write + snapctl start + birdc
	// configure every reconcile tick would otherwise generate snapd
	// service-control changes (same contention class as the snap-refresh race)
	// and a pointless BIRD reload. The liveness check means a BIRD that
	// crashed/stopped while the daemon stayed up is still brought back.
	if current, err := os.ReadFile(paths.BirdConfigFile()); err == nil && string(current) == content {
		if _, err := shared.RunCommand(ctx, filepath.Join(paths.Wrappers(), "birdc"), "show", "status"); err == nil {
			return nil
		}
	}

	candidate := filepath.Join(paths.BirdConfigDir(), "80-bgp-attach.candidate")
	if err := os.WriteFile(candidate, []byte(content), 0o600); err != nil {
		return fmt.Errorf("failed to write BIRD candidate config: %w", err)
	}
	defer os.Remove(candidate)

	birdBin := "bird"
	if snapRoot := os.Getenv("SNAP"); snapRoot != "" {
		birdBin = filepath.Join(snapRoot, "usr/sbin/bird")
	}
	if _, err := shared.RunCommand(ctx, birdBin, "-p", "-c", candidate); err != nil {
		return fmt.Errorf("invalid BIRD config: %w", err)
	}

	// The candidate validated; commit it to the real config file that the BIRD
	// snap service reads.
	if err := os.WriteFile(paths.BirdConfigFile(), []byte(content), 0644); err != nil {
		return fmt.Errorf("failed to write BIRD config: %w", err)
	}

	if err := snap.Start(ctx, BirdService, true); err != nil {
		return err
	}

	var lastErr error
	for i := 0; i < 10; i++ {
		_, err := shared.RunCommand(ctx, filepath.Join(paths.Wrappers(), "birdc"), "configure")
		if err == nil {
			return nil
		}
		lastErr = err
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("birdc configure failed: %w", lastErr)
}
