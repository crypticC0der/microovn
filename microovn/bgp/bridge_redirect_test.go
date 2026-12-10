package bgp

import (
	"strings"
	"testing"

	"github.com/canonical/microovn/microovn/api/types"
)

func TestBridgeRedirectBlockDiscover(t *testing.T) {
	target := bridgeTarget{
		Bridge:     "br-bgp",
		RouterPort: "lrp-ext",
		FabricMAC:  "02:00:00:00:00:01",
		Discover:   true,
	}
	got := bridgeRedirectBlock(0, target, 65101, "import all;", "advertisements")

	for _, want := range []string{
		`local as 65101;`,
		"neighbor range fe80::/10 external;",
		`dynamic name "bridge_0_discover_";`,
		"next hop self ebgp;",
		"extended next hop on;",
		"require extended next hop on;",
		"import all;",
		`proto = "advertisements"`,
		"bfd { passive yes; };",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("bridgeRedirectBlock discover missing %q:\n%s", want, got)
		}
	}

	// Internal-port redirect: no VRF, no explicit source-address/strict-bind (the
	// internal port's EUI-64 link-local is the source).
	for _, banned := range []string{"vrf ", "source address", "strict bind;"} {
		if strings.Contains(got, banned) {
			t.Errorf("bridgeRedirectBlock discover unexpectedly emits %q:\n%s", banned, got)
		}
	}

	// The redirect must bind the internal port, never the bridge netdev.
	if strings.Contains(got, `interface "br-bgp";`) {
		t.Errorf("redirect discover must bind the internal port, not the bridge:\n%s", got)
	}
	if !strings.Contains(got, `interface "mp`) {
		t.Errorf("redirect discover is missing the internal-port interface:\n%s", got)
	}
}

func TestBridgeRedirectBlockLinkLocal(t *testing.T) {
	target := bridgeTarget{
		Bridge:     "br-bgp",
		RouterPort: "lrp-ext",
		FabricMAC:  "02:00:00:00:00:02",
		Peers:      []types.Peer{{Address: "fe80::ff:fe00:2", ASN: 65000}},
	}
	got := bridgeRedirectBlock(1, target, 65101, "import all;", "advertisements")

	for _, want := range []string{
		"protocol bgp bridge_1_peer_0 {",
		`local as 65101;`,
		"neighbor fe80::ff:fe00:2 as 65000;",
		"next hop self ebgp;",
		"bfd { passive yes; };",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("bridgeRedirectBlock link-local missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "neighbor range") {
		t.Errorf("link-local redirect must not render a discover range:\n%s", got)
	}
	for _, banned := range []string{"vrf ", "strict bind;", "source address"} {
		if strings.Contains(got, banned) {
			t.Errorf("link-local redirect unexpectedly emits %q:\n%s", banned, got)
		}
	}
}

func TestMappingHasKey(t *testing.T) {
	mapping := "br-bgp=mp12345678b,att-ext=mpdeadbeefb"
	if !mappingHasKey(mapping, "br-bgp") {
		t.Error("expected br-bgp key present")
	}
	if !mappingHasKey(mapping, "att-ext") {
		t.Error("expected att-ext key present")
	}
	if mappingHasKey(mapping, "missing") {
		t.Error("unexpected key match")
	}
	if mappingHasKey("", "br-bgp") {
		t.Error("empty mapping must match nothing")
	}
}
