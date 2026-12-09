package bgp

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/canonical/lxd/shared/logger"
	microTypes "github.com/canonical/microcluster/v3/microcluster/types"

	"github.com/canonical/microovn/microovn/api/types"
	"github.com/canonical/microovn/microovn/database"
	ovnCmd "github.com/canonical/microovn/microovn/ovn/cmd"
	"github.com/canonical/microovn/microovn/snap"
)

// attachReconcileInterval is how often the attach reconciler re-discovers the
// desired state from the external-id markers and converges to it.
const attachReconcileInterval = 30 * time.Second

var reconcilerOnce sync.Once

// StartReconciler starts the attach reconciler goroutine once per daemon
// process. It is called from several lifecycle hooks (OnStart and after
// bootstrap/join), guarded by a sync.Once so at most one goroutine runs. The
// goroutine lives for the daemon's lifetime; it uses its own context that still
// carries a logger, because the microcluster database layer fetches one from the
// context and errors with "Logger does not exist on context" otherwise.
func StartReconciler(s microTypes.State) {
	reconcilerOnce.Do(func() {
		logger.Info("Starting BGP attach reconciler")
		go func() {
			ctx := microTypes.ContextWithLogger(context.Background())
			ticker := time.NewTicker(attachReconcileInterval)
			defer ticker.Stop()
			for {
				if err := ReconcileAttach(ctx, s); err != nil {
					logger.Warnf("BGP attach reconciliation failed: %v", err)
				}
				<-ticker.C
			}
		}()
	})
}

// ReconcileAttach performs one converge pass: it reads the attach markers, the
// bridge-peering markers and the chassis knobs from OVS/OVN and reconciles the
// running state to match (attach new, detach removed, re-apply changed, render
// one composed BIRD config). It is safe to call repeatedly.
func ReconcileAttach(ctx context.Context, s microTypes.State) error {
	// BGP integration only makes sense on a node running the OVS switch. Skip
	// the whole pass cheaply otherwise, so central-only nodes don't block on the
	// (30s) switch DB wait every tick and log reconciler failures for a feature
	// they haven't enabled.
	if !switchServiceActive(ctx, s) {
		return nil
	}

	// Mutual exclusion: managed (own-topology) BGP and the dynamic paths must not
	// both drive a node. If we can't confirm the managed path is absent (an NB
	// blip), skip this tick conservatively rather than risk both driving BIRD.
	managed, err := HasManagedBgp(ctx, s)
	if err != nil {
		logger.Warnf("Failed to check whether managed BGP is active, skipping attach: %v", err)
		return nil
	}
	if managed {
		if err := teardownInterconnect(ctx, s); err != nil {
			logger.Warnf("Failed to tear down interconnect: %v", err)
		}
		return nil
	}

	// Discover both independent path families in the same tick.
	attachTargets, attachTagged, attachForeign, err := discoverAttachTargets(ctx, s)
	if err != nil {
		return err
	}
	attachTaggedSet := map[string]bool{}
	for _, l := range attachTagged {
		attachTaggedSet[l] = true
	}
	attachForeignSet := map[string]bool{}
	for _, l := range attachForeign {
		attachForeignSet[l] = true
	}

	bridgeTargets, bridgeTagged, err := discoverBridgeTargets(ctx, s)
	if err != nil {
		return err
	}
	bridgeTaggedSet := map[string]bool{}
	for _, b := range bridgeTagged {
		bridgeTaggedSet[b] = true
	}

	ownedAttach, err := ownedAttachPorts(ctx, s)
	if err != nil {
		return err
	}
	ownedBridge, err := ownedBridgeTargets(ctx, s)
	if err != nil {
		return err
	}

	// Detach only owned targets that are affirmatively not-ours: the intent
	// marker was removed (not in "tagged") or, for attach, the router moved to
	// another chassis (in "foreign"). A target still tagged but unresolved this
	// pass (a transient read error) is kept, so a transient failure never tears
	// down a live BGP session.
	detachedAny := false
	for _, routerPort := range ownedAttach {
		if !attachTaggedSet[routerPort] || attachForeignSet[routerPort] {
			if detachErr := detachPort(ctx, s, routerPort); detachErr != nil {
				logger.Warnf("Failed to detach %s: %v", routerPort, detachErr)
			} else {
				detachedAny = true
			}
		}
	}
	for _, bridge := range ownedBridge {
		if !bridgeTaggedSet[bridge] {
			if detachErr := detachBridgeTarget(ctx, s, bridge); detachErr != nil {
				logger.Warnf("Failed to detach bridge %s: %v", bridge, detachErr)
			} else {
				detachedAny = true
			}
		}
	}

	// Mutual exclusion: attach and bridge-peering are alternative datapaths — a
	// chassis runs one or the other, never both. When both intents are present,
	// hold (do not reconcile, detach, render or tear down beyond the already-done
	// detach of affirmatively-removed targets) and surface a visible error
	// instead of silently reconciling one and skipping the other.
	if bothDynamicIntents(attachTagged, attachForeign, bridgeTagged) {
		logger.Errorf("attach and bridge-peering are mutually exclusive, but both are configured on %s (attach LRPs: %v; bridges: %v); keep one and remove the other", s.Name(), attachTagged, bridgeTagged)
		return nil
	}

	if len(attachTargets) == 0 && len(bridgeTargets) == 0 {
		// No resolved local targets of either family this pass. Stop BIRD only
		// when every tagged port/bridge is affirmatively gone AND we either tore
		// something down this pass or BIRD still runs a microovn-generated
		// config (e.g. a previous teardown failed). A tagged target that failed
		// to resolve transiently survives an NB/leader-election blip.
		attachNoLocal := len(attachTagged) == len(attachForeign)
		bridgeNoLocal := len(bridgeTagged) == 0
		if attachNoLocal && bridgeNoLocal {
			if err := teardownInterconnect(ctx, s); err != nil {
				logger.Warnf("Failed to tear down interconnect: %v", err)
			}
			if detachedAny || birdConfigIsAttach() {
				return stopAndResetBird(ctx, s)
			}
		}
		return nil
	}

	// The dynamic paths require OVN >= 26.03 on the central side (they are
	// anchored on dynamic-routing-vrf-id); skip (never hard-fail) if unproven.
	supports, northdVersion, err := centralSupportsAttach(ctx, s)
	if err != nil {
		logger.Warnf("Unable to determine central OVN version, skipping attach: %v", err)
		return nil
	}
	if !supports {
		logger.Warnf("Central OVN is older than 26.03; skipping attach reconciliation")
		return nil
	}
	if !supportsSlash31LRP(northdVersion) {
		for _, t := range attachTargets {
			if t.LocalIP.IsValid() && t.LocalIP.Bits() == 31 {
				logger.Warnf("router port %s uses a /31 transit prefix, which needs central OVN >= 26.03.3 (central is %s); prefer a /30", t.RouterPort, northdVersion)
			}
		}
	}

	// Numbered bridge-peering (/32 on-link) depends on learned-route
	// out-of-subnet nexthop handling first released in OVN 26.03.1. Skip only the
	// numbered bridge targets on an older central; the attach path's 26.03 gate
	// is deliberately left unchanged.
	if !supportsNumberedBridgePeering(northdVersion) {
		kept := bridgeTargets[:0]
		for _, t := range bridgeTargets {
			if t.LocalIP.IsValid() {
				logger.Warnf("numbered bridge-peering on %s needs central OVN >= 26.03.1 (central is %s); skipping", t.Bridge, northdVersion)
			} else {
				kept = append(kept, t)
			}
		}
		bridgeTargets = kept
	}

	// If every target was filtered out by the bridge version gate, hold rather
	// than rendering an empty config or tearing down a still-intended path.
	if len(attachTargets) == 0 && len(bridgeTargets) == 0 {
		return nil
	}

	routerID, asn, advertise, imp, err := readAttachKnobs(ctx, s)
	if err != nil {
		return err
	}

	// Learn tables: attach and bridge-peering resolve independently (they anchor
	// distinct routers). Each defaults to the Neutron chassis-router convention
	// (10) when nothing pins it. Attach resolves a per-target (per-router) learn
	// table during discovery; this chassis-wide value is only the fallback for
	// a target whose router pins none.
	var attachLearn uint32
	if len(attachTargets) > 0 {
		attachLearn = defaultLearnTable
	}
	var bridgeLearn uint32
	if len(bridgeTargets) > 0 {
		bridgeLearn, err = resolveBridgeLearnTable(ctx, s, bridgeTargets)
		if err != nil {
			return err
		}
	}

	// advertise-table defaults to the Neutron main-router convention (42).
	if advertise == 0 {
		advertise = defaultAdvertiseTable
	}

	if routerID == "" {
		routerID = generateBGPRouterID(s.Name())
	}
	if asn == 0 {
		asnStr, err := generateAsnFromClusterMemberID(ctx, s, [2]uint64{4210000000, 4294967294})
		if err != nil {
			return err
		}
		n, err := strconv.ParseUint(asnStr, 10, 32)
		if err != nil {
			return fmt.Errorf("failed to parse auto-selected ASN %q: %w", asnStr, err)
		}
		asn = uint32(n)
	}

	// Compose the structured underlay (if persisted) under the shared render.
	var underlay *UnderlayConfig
	if uc, ok, err := readUnderlayConfig(); err != nil {
		return err
	} else if ok {
		underlay = &uc
	}

	var cfg *attachConfig
	if len(attachTargets) > 0 {
		cfg = &attachConfig{
			RouterID:       routerID,
			LocalASN:       asn,
			AdvertiseTable: advertise,
			LearnTable:     attachLearn,
			ImportPolicy:   imp,
			Targets:        attachTargets,
			Underlay:       underlay,
		}
	}
	// A multi-provider attach must keep each provider on distinct learn and
	// advertise tables (BIRD allows one kernel syncer per table); refuse rather
	// than render a config BIRD will wedge on.
	if cfg != nil && attachMultiProvider(*cfg) {
		if err := validateMultiProviderTargets(*cfg); err != nil {
			logger.Errorf("multi-provider attach configuration invalid: %v", err)
			return nil
		}
	}

	var bcfg *bridgeConfig
	if len(bridgeTargets) > 0 {
		bcfg = &bridgeConfig{
			RouterID:       routerID,
			LocalASN:       asn,
			AdvertiseTable: advertise,
			LearnTable:     bridgeLearn,
			ImportPolicy:   imp,
			Targets:        bridgeTargets,
			Underlay:       underlay,
		}
	}

	// Reconcile each desired attach target. Preflight runs only for targets we
	// don't yet own; every target is then passed through the idempotent
	// attachUplink. Errors are isolated per target.
	ownedSet := map[string]bool{}
	for _, routerPort := range ownedAttach {
		ownedSet[routerPort] = true
	}
	var convergedAttach []attachTarget
	for _, t := range attachTargets {
		if err := validateAttachAddressing(t.Peers, t.LocalIP, effectiveLocalASN(*cfg, t)); err != nil {
			logger.Warnf("attach addressing invalid for %s: %v", t.RouterPort, err)
			continue
		}
		if !ownedSet[t.RouterPort] {
			if alreadyAttached(ctx, s, t) {
				if err := addOwnedPort(ctx, s, t.RouterPort); err != nil {
					logger.Warnf("failed to re-journal %s: %v", t.RouterPort, err)
					continue
				}
				ownedSet[t.RouterPort] = true
			} else if err := preflightAttach(ctx, s, *cfg, t); err != nil {
				logger.Warnf("attach preflight failed for %s: %v", t.RouterPort, err)
				continue
			}
		}
		if err := attachUplink(ctx, s, *cfg, t); err != nil {
			logger.Warnf("failed to attach %s: %v", t.RouterPort, err)
			continue
		}
		convergedAttach = append(convergedAttach, t)
	}

	// Reconcile each desired bridge-peering target through the idempotent
	// bridgeUplink (which journals ownership itself).
	var convergedBridge []bridgeTarget
	for _, t := range bridgeTargets {
		if err := validateBridgeAddressing(t.Peers, t.Discover, t.LocalIP, asn); err != nil {
			logger.Warnf("bridge-peering addressing invalid for %s: %v", t.Bridge, err)
			continue
		}
		if err := bridgeUplink(ctx, s, *bcfg, t); err != nil {
			logger.Warnf("failed to attach bridge %s: %v", t.Bridge, err)
			continue
		}
		convergedBridge = append(convergedBridge, t)
	}

	// Render BIRD only if no previously-attached target failed transiently: keep
	// the last-good config rather than drop a live peer. Attach uses the redirect
	// option as the "previously ours" marker; bridge uses the port-mapping entry.
	convergedSet := make(map[string]bool, len(convergedAttach))
	for _, t := range convergedAttach {
		convergedSet[t.RouterPort] = true
	}
	for _, l := range attachTagged {
		if attachForeignSet[l] || convergedSet[l] {
			continue
		}
		if ours, err := attachRedirectIsOurs(ctx, s, l); err != nil || ours {
			return nil
		}
	}
	convergedBridgeSet := make(map[string]bool, len(convergedBridge))
	for _, t := range convergedBridge {
		convergedBridgeSet[t.Bridge] = true
	}
	for _, b := range bridgeTagged {
		if convergedBridgeSet[b] {
			continue
		}
		if ours, err := bridgeMappingIsOurs(ctx, s, b); err != nil || ours {
			return nil
		}
	}

	reg := cfg
	if reg != nil {
		reg.Targets = convergedAttach
	}
	breg := bcfg
	if breg != nil {
		breg.Targets = convergedBridge
	}
	if err := writeBirdConfig(ctx, reg, breg); err != nil {
		return err
	}

	// Bring the fabric-facing interconnect bridge and its forwarding rules in
	// line once the datapath is active. Steering is installed for each active
	// bridge-peering target so its NIC traffic reaches the fabric localnet patch
	// (the ingress into OVN at the chassis fabric LRP). Failures are logged, not
	// fatal.
	var steerBridges []steerBridge
	for _, t := range convergedBridge {
		steerBridges = append(steerBridges, steerBridge{Name: t.Bridge, Vlan: t.Vlan, IPv4: t.LocalIP, FabricLRPMAC: t.FabricMAC})
	}
	if err := reconcileInterconnect(ctx, s, steerBridges); err != nil {
		logger.Warnf("Failed to reconcile interconnect: %v", err)
	}
	return nil
}

// stopAndResetBird stops BIRD and resets its config so a stopped daemon isn't
// left with a config that references removed veths. On a hybrid node with a
// persisted underlay it instead keeps BIRD running and re-renders the
// underlay-only config (dropping just the attach half). The attach config is
// only reset after a successful stop: if the stop fails, the attach-generated
// config (and its marker) stays in place so the next tick can retry the
// teardown via birdConfigIsAttach rather than silently leaving BIRD running on
// a default config.
func stopAndResetBird(ctx context.Context, s microTypes.State) error {
	if uc, ok, err := readUnderlayConfig(); err != nil {
		return err
	} else if ok {
		// Hybrid teardown: the underlay session is still wanted, so re-render it
		// in place of the attach config rather than stopping BIRD.
		return applyBirdConfig(ctx, renderUnderlay(uc))
	}
	if err := snap.Stop(ctx, BirdService, true); err != nil {
		logger.Warnf("Failed to stop BIRD: %v", err)
		return err
	}
	return resetBirdConfig(ctx)
}

// switchServiceActive reports whether the local node has the OVS switch service
// enabled (i.e. it is a chassis, not a central-only node).
func switchServiceActive(ctx context.Context, s microTypes.State) bool {
	name := s.Name()
	active := false
	err := s.Database().Transaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		services, err := database.GetServices(ctx, tx, database.ServiceFilter{Member: &name})
		if err != nil {
			return err
		}
		for _, svc := range services {
			if svc.Service == types.SrvSwitch {
				active = true
			}
		}
		return nil
	})
	return err == nil && active
}

// HasAttach reports whether a dynamic BGP datapath (attach or bridge-peering)
// is in use on this node: at least one LRP tagged with the attach marker is
// pinned to this chassis, or at least one OVS bridge carries the bridge-peering
// peers intent. It gates the mutual exclusions against managed BGP, `setup
// bird` and the underlay around the reconciler-driven configs.
func HasAttach(ctx context.Context, s microTypes.State) (bool, error) {
	targets, _, _, err := discoverAttachTargets(ctx, s)
	if err != nil {
		return false, err
	}
	if len(targets) > 0 {
		return true, nil
	}
	bridges, _, err := discoverBridgeTargets(ctx, s)
	if err != nil {
		return false, err
	}
	return len(bridges) > 0, nil
}

// bothDynamicIntents reports whether both the attach and bridge-peering intents
// are present locally (the mutual-exclusion trigger). Intent is the tagged
// marker presence, not the resolved-target count, so the check is robust to a
// transient resolution error on either side: attach counts a tagged LRP whose
// router is not pinned elsewhere (len(attached) > len(foreign)), and bridge
// counts any bridge carrying the peers key.
func bothDynamicIntents(attachTagged, attachForeign, bridgeTagged []string) bool {
	return (len(attachTagged) > len(attachForeign)) && len(bridgeTagged) > 0
}

// HasManagedBgp reports whether the managed (own-topology) BGP path is active,
// detected by the presence of a microovn-created router for this chassis.
func HasManagedBgp(ctx context.Context, s microTypes.State) (bool, error) {
	out, err := ovnCmd.NBCtlCluster(ctx, s, ovnCmd.DefaultDBStateWait, "--bare", "--columns=name",
		"find", "Logical_Router", fmt.Sprintf("external_ids:%s=%s", BgpManagedTag, getBgpManagedTagValue(s)))
	if err != nil {
		return false, err
	}
	names := parseOvnFind(out)
	for _, name := range names {
		if strings.HasPrefix(name, "lr-"+s.Name()+"-microovn") {
			return true, nil
		}
	}
	return false, nil
}
