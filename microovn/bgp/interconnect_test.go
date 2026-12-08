package bgp

import (
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestProviderSwitchFindCond(t *testing.T) {
	// The provider switch is selected by the neutral microovn-bgp-provider marker:
	// a plain external_ids:key=value find condition (no colon escaping — the key
	// has no colon, unlike Neutron's old "neutron:provnet-network-type"), so any
	// CMS can set it.
	got := providerSwitchFindCond()
	want := "external_ids:microovn-bgp-provider=true"
	if got != want {
		t.Fatalf("providerSwitchFindCond = %q, want %q", got, want)
	}
}

func TestSwitchLspOfTypeArgs(t *testing.T) {
	// A switch's single type=localnet (or type=router) port is found by
	// enumerating that LSP type and selecting the one in the switch's ports set —
	// not by searching a (nonexistent) Logical_Switch_Port.logical_switch column.
	cases := []struct {
		typ  string
		want []string
	}{
		{"localnet", []string{"find", "Logical_Switch_Port", "type=localnet"}},
		{"router", []string{"find", "Logical_Switch_Port", "type=router"}},
	}
	for _, c := range cases {
		if got := switchLspOfTypeArgs(c.typ); !reflect.DeepEqual(got, c.want) {
			t.Errorf("switchLspOfTypeArgs(%q) = %v, want %v", c.typ, got, c.want)
		}
	}
}

func TestPortsContainsCond(t *testing.T) {
	// The switch<->port association lives in Logical_Switch.ports, so membership
	// is tested with the ports{>=}<uuid> idiom used elsewhere in the codebase.
	const lspUUID = "01234567-89ab-cdef-0123-456789abcdef"
	got := portsContainsCond(lspUUID)
	want := "ports{>=}" + lspUUID
	if got != want {
		t.Fatalf("portsContainsCond(%q) = %q, want %q", lspUUID, got, want)
	}
}

func TestPhysnetLocalnetArgs(t *testing.T) {
	// The interconnect localnet is found alongside the provider localnet by
	// enumerating every type=localnet LSP on the provider physnet, then dropping
	// the provider's own.
	got := physnetLocalnetArgs("provnet1")
	want := []string{"find", "Logical_Switch_Port", "type=localnet", "options:network_name=provnet1"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("physnetLocalnetArgs(provnet1) = %v, want %v", got, want)
	}
}

func TestParseOvnFindPairs(t *testing.T) {
	// --bare --columns=_uuid,name emits one column per line with a blank line
	// between records, so two columns are NOT on the same line. The parser must
	// flatten the interleaved field sequence and walk it in pairs.
	in := strings.Join([]string{
		"41848bf1-5ccc-4481-8448-115704ff3193",
		"prov-sw-localnet",
		"",
		"e930d1ba-4359-497f-a138-135632cbccf9",
		"lsp-ext-localnet",
		"",
		"e86723d5-5e27-473f-a1be-3f83c6153895",
		"ic-sw-localnet",
		"",
	}, "\n")
	got := parseOvnFindPairs(in)
	want := [][2]string{
		{"41848bf1-5ccc-4481-8448-115704ff3193", "prov-sw-localnet"},
		{"e930d1ba-4359-497f-a138-135632cbccf9", "lsp-ext-localnet"},
		{"e86723d5-5e27-473f-a1be-3f83c6153895", "ic-sw-localnet"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parseOvnFindPairs = %v, want %v", got, want)
	}

	// A trailing newline (the real command's output) must not yield a dangling
	// half-pair.
	if got := parseOvnFindPairs("uuid1\nname1\n"); !reflect.DeepEqual(got, [][2]string{{"uuid1", "name1"}}) {
		t.Fatalf("parseOvnFindPairs trailing newline = %v, want a single pair", got)
	}
}

func TestSingleFindName(t *testing.T) {
	// The localnet LSP name is returned verbatim from the find result, so a
	// segment-scoped name that does not match provnet-<switch-id> is still used.
	const segmentLsp = "provnet-11111111-2222-3333-4444-555555555555"
	got, err := singleFindName(segmentLsp + "\n")
	if err != nil {
		t.Fatalf("singleFindName returned error: %v", err)
	}
	if got != segmentLsp {
		t.Fatalf("singleFindName = %q, want %q", got, segmentLsp)
	}

	if _, err := singleFindName(""); err == nil {
		t.Fatal("singleFindName on empty result should error")
	}
	if _, err := singleFindName("a\nb\n"); err == nil {
		t.Fatal("singleFindName on two rows should error")
	}
}

func TestInterconnectFlows(t *testing.T) {
	got := interconnectFlows(2, 28, "02:00:00:00:00:01")
	want := []string{
		"cookie=0x6d6963726f706f63,priority=10,in_port=2,actions=mod_dl_dst:02:00:00:00:00:01,output:28",
		"cookie=0x6d6963726f706f63,priority=10,in_port=28,actions=output:2",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("interconnectFlows(2, 28) = %v, want %v", got, want)
	}
}

func TestBridgeSteerFlows(t *testing.T) {
	// nic=1 (physical NIC on the operator bridge), fabricPatch=44 (fabric localnet
	// patch on the operator bridge), transit IPv4 10.0.0.1/32, fabric LRP MAC,
	// no provider patch (un-suffixed single-provider).
	got := bridgeSteerFlows(1, 44, 0, netip.MustParseAddr("10.0.0.1"), "02:00:00:00:00:02", "", 0)
	want := []string{
		"cookie=0x6d6963726f706f63,priority=1000,ip,in_port=1,nw_dst=10.0.0.1/32,actions=NORMAL",
		"cookie=0x6d6963726f706f63,priority=1000,ipv6,in_port=1,ipv6_dst=fe80::/10,actions=NORMAL",
		"cookie=0x6d6963726f706f63,priority=900,ip,in_port=1,actions=mod_dl_dst:02:00:00:00:00:02,output:44",
		"cookie=0x6d6963726f706f63,priority=900,ipv6,in_port=1,actions=mod_dl_dst:02:00:00:00:00:02,output:44",
		"cookie=0x6d6963726f706f63,priority=900,in_port=44,actions=output:1",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("bridgeSteerFlows(1, 44, 10.0.0.1) = %v, want %v", got, want)
	}
}

func TestBridgeSteerFlowsPerVlan(t *testing.T) {
	// A numbered per-VLAN provider (vlan 100) adds provider steering at priority
	// 950 (dl_vlan + strip_vlan + mod_dl_dst to the provider ingress MAC), above
	// the blanket fabric steer (900).
	got := bridgeSteerFlows(1, 44, 45, netip.MustParseAddr("10.0.0.1"), "02:00:00:00:00:02", "02:00:00:00:00:03", 100)

	hasSubstr := func(substr string) bool {
		for _, f := range got {
			if strings.Contains(f, substr) {
				return true
			}
		}
		return false
	}
	for _, want := range []string{
		"priority=950,ip,dl_vlan=100,in_port=1,actions=strip_vlan,mod_dl_dst:02:00:00:00:00:03,output:45",
		"priority=950,ipv6,dl_vlan=100,in_port=1,actions=strip_vlan,mod_dl_dst:02:00:00:00:00:03,output:45",
		"priority=950,in_port=45,actions=output:1",
		"priority=900,ip,in_port=1,actions=mod_dl_dst:02:00:00:00:00:02,output:44",
	} {
		if !hasSubstr(want) {
			t.Errorf("per-VLAN steer missing %q: %v", want, got)
		}
	}
	// Provider steer (950) outranks the blanket steer (900).
	firstBlanket := -1
	firstProvider := -1
	for i, f := range got {
		if firstBlanket == -1 && strings.Contains(f, "priority=900,") {
			firstBlanket = i
		}
		if firstProvider == -1 && strings.Contains(f, "priority=950,") {
			firstProvider = i
		}
	}
	if firstProvider == -1 || firstBlanket == -1 || firstProvider > firstBlanket {
		t.Errorf("provider steer must precede the blanket steer: %v", got)
	}
}

func TestBridgeSteerFlowsDiscoverNoIpv4(t *testing.T) {
	// A discover target has no IPv4: the local-delivery exception for the
	// bridge's own IPv4 is omitted (there is none), but the link-local exception
	// and the fabric steer remain.
	flows := bridgeSteerFlows(7, 99, 0, netip.Addr{}, "02:00:00:00:00:02", "", 0)
	for _, f := range flows {
		if strings.Contains(f, "nw_dst=") {
			t.Errorf("discover steer must not emit an IPv4 exception: %q", f)
		}
	}
	if !slices.Contains(flows, "cookie=0x6d6963726f706f63,priority=1000,ipv6,in_port=7,ipv6_dst=fe80::/10,actions=NORMAL") {
		t.Errorf("discover steer missing link-local exception: %v", flows)
	}
}

func TestBridgeSteerFlowsLocalDeliveryExceptions(t *testing.T) {
	// The local-delivery exceptions must render the bridge's own IPv4 and the
	// link-local IPv6 range above the blanket steer, and at a priority that
	// outranks the steer so the bridge's own IP (and its BGP session) is
	// delivered locally instead of being diverted into the fabric patch.
	flows := bridgeSteerFlows(7, 99, 0, netip.MustParseAddr("192.0.2.1"), "02:00:00:00:00:02", "", 0)

	assertFlowSubstr := func(flows []string, substr string) {
		t.Helper()
		for _, f := range flows {
			if strings.Contains(f, substr) {
				return
			}
		}
		t.Fatalf("no flow contains %q; flows=%v", substr, flows)
	}
	assertFlowSubstr(flows, "priority=1000,ip,in_port=7,nw_dst=192.0.2.1/32,actions=NORMAL")
	assertFlowSubstr(flows, "priority=1000,ipv6,in_port=7,ipv6_dst=fe80::/10,actions=NORMAL")

	// The exceptions must be listed above (before) the blanket steer so they are
	// installed first, and their priority must outrank it.
	exceptions := flows[:2]
	steers := flows[2:]
	for _, e := range exceptions {
		if !strings.HasPrefix(e, "cookie="+interconnectFlowCookie+",priority=1000,") {
			t.Errorf("exception flow is not priority 1000: %q", e)
		}
	}
	if len(steers) == 0 {
		t.Fatal("no steer flows after the exceptions")
	}
	for _, s := range steers {
		if strings.Contains(s, "priority=1000") {
			t.Errorf("steer flow unexpectedly at priority 1000: %q", s)
		}
	}
	if steers[0] != "cookie=0x6d6963726f706f63,priority=900,ip,in_port=7,actions=mod_dl_dst:02:00:00:00:00:02,output:99" {
		t.Errorf("blanket IPv4 steer not preserved: %q", steers[0])
	}
	if steers[2] != "cookie=0x6d6963726f706f63,priority=900,in_port=99,actions=output:7" {
		t.Errorf("return flow not preserved: %q", steers[2])
	}
}

func TestInterconnectMapping(t *testing.T) {
	cases := []struct {
		name    string
		current string
		physnet string
		want    string
	}{
		{"add to empty", "", "physnet1", "physnet1:microovn-ic"},
		{"add alongside unrelated", "physnet1:br-provider", "physnet2",
			"physnet1:br-provider,physnet2:microovn-ic"},
		{"remove on empty physnet", "physnet1:microovn-ic", "", ""},
		{"replace on physnet change", "physnet1:microovn-ic,datacentre:br-ex", "physnet2",
			"datacentre:br-ex,physnet2:microovn-ic"},
		{"no-op when already present", "physnet1:microovn-ic", "physnet1",
			"physnet1:microovn-ic"},
		{"preserves malformed entries", "physnet1:microovn-ic,leftover", "physnet2",
			"leftover,physnet2:microovn-ic"},
	}
	for _, c := range cases {
		if got := interconnectMapping(c.current, c.physnet); got != c.want {
			t.Errorf("%s: interconnectMapping(%q, %q) = %q, want %q", c.name, c.current, c.physnet, got, c.want)
		}
	}
}

func TestBridgeMapping(t *testing.T) {
	cases := []struct {
		name    string
		current string
		bridge  string
		physnet string
		want    string
	}{
		{"register fabric bridge", "datacentre:br-ex", "br-bgp", "extnet",
			"datacentre:br-ex,extnet:br-bgp"},
		{"no-op when already mapped", "extnet:br-bgp", "br-bgp", "extnet",
			"extnet:br-bgp"},
		{"adds a second physnet for the same bridge", "extnet:br-bgp", "br-bgp", "provnet1",
			"extnet:br-bgp,provnet1:br-bgp"},
		{"preserves unrelated entries only", "physnet1:br-provider", "br-bgp", "",
			"physnet1:br-provider"},
	}
	for _, c := range cases {
		if got := bridgeMapping(c.current, c.bridge, c.physnet); got != c.want {
			t.Errorf("%s: bridgeMapping(%q, %q, %q) = %q, want %q", c.name, c.current, c.bridge, c.physnet, got, c.want)
		}
	}
}

func TestBridgeUnmapping(t *testing.T) {
	cases := []struct {
		name    string
		current string
		bridge  string
		physnet string
		want    string
	}{
		{"remove provider keeps fabric", "extnet:br-bgp,provnet1:br-bgp", "br-bgp", "provnet1",
			"extnet:br-bgp"},
		{"remove missing pair is a no-op", "extnet:br-bgp", "br-bgp", "provnet1",
			"extnet:br-bgp"},
		{"empty physnet no-op", "extnet:br-bgp,provnet1:br-bgp", "br-bgp", "",
			"extnet:br-bgp,provnet1:br-bgp"},
		{"removes to empty", "provnet1:br-bgp", "br-bgp", "provnet1", ""},
	}
	for _, c := range cases {
		if got := bridgeUnmapping(c.current, c.bridge, c.physnet); got != c.want {
			t.Errorf("%s: bridgeUnmapping(%q, %q, %q) = %q, want %q", c.name, c.current, c.bridge, c.physnet, got, c.want)
		}
	}
}

func TestMappingHas(t *testing.T) {
	if !mappingHas("extnet:br-bgp,provnet1:br-bgp", "provnet1", "br-bgp") {
		t.Error("mappingHas(provnet1, br-bgp) = false, want true")
	}
	if mappingHas("extnet:br-bgp", "provnet1", "br-bgp") {
		t.Error("mappingHas(provnet1, br-bgp) = true, want false")
	}
}

func TestProviderPhysnetForVlan(t *testing.T) {
	facts := interconnectFacts{Providers: []interconnectProvider{
		{Vlan: 0, ProviderPhysnet: "provnet0"},
		{Vlan: 100, ProviderPhysnet: "provnet100"},
	}}
	if got := providerPhysnetForVlan(facts, 100); got != "provnet100" {
		t.Errorf("providerPhysnetForVlan(100) = %q, want provnet100", got)
	}
	if got := providerPhysnetForVlan(facts, 0); got != "provnet0" {
		t.Errorf("providerPhysnetForVlan(0) = %q, want provnet0", got)
	}
	if got := providerPhysnetForVlan(facts, 200); got != "" {
		t.Errorf("providerPhysnetForVlan(200) = %q, want empty", got)
	}
}

func TestMappingPhysnet(t *testing.T) {
	physnet, ok := mappingPhysnet("extnet:br-bgp,provnet1:microovn-ic", "br-bgp")
	if !ok || physnet != "extnet" {
		t.Fatalf("mappingPhysnet(br-bgp) = (%q, %v), want (extnet, true)", physnet, ok)
	}
	if physnet, ok := mappingPhysnet("extnet:br-bgp", "br-missing"); ok || physnet != "" {
		t.Fatalf("mappingPhysnet(br-missing) = (%q, %v), want (\"\", false)", physnet, ok)
	}
}

func TestNormalizeMAC(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"02:00:00:00:00:01", "02:00:00:00:00:01", true},
		{"AA:BB:CC:DD:EE:FF", "aa:bb:cc:dd:ee:ff", true},
		{" 02:00:00:00:00:01 ", "02:00:00:00:00:01", true},
		{"01:00:00:00:00:00", "", false}, // multicast bit set
		{"ff:ff:ff:ff:ff:ff", "", false}, // broadcast
		{"garbage", "", false},
		{"", "", false},
		{"02:00:00:00:00", "", false}, // too short
	}
	for _, c := range cases {
		got, ok := normalizeMAC(c.in)
		if ok != c.ok || got != c.want {
			t.Errorf("normalizeMAC(%q) = (%q, %v), want (%q, %v)", c.in, got, ok, c.want, c.ok)
		}
	}
}
