# This is a bash shell fragment -*- bash -*-
load "${ABS_TOP_TEST_DIRNAME}test_helper/setup_teardown/$(basename "${BATS_TEST_FILENAME//.bats/.bash}")"

setup() {
    load ${ABS_TOP_TEST_DIRNAME}test_helper/common.bash
    load ${ABS_TOP_TEST_DIRNAME}test_helper/lxd.bash
    load ${ABS_TOP_TEST_DIRNAME}test_helper/microovn.bash
    load ${ABS_TOP_TEST_DIRNAME}test_helper/bgp_utils.bash

    load ${ABS_TOP_TEST_DIRNAME}../.bats/bats-support/load.bash
    load ${ABS_TOP_TEST_DIRNAME}../.bats/bats-assert/load.bash

    assert [ -n "$TEST_CONTAINER" ]
    assert [ -n "$BGP_PEER" ]
}

teardown() {
    print_diagnostics_on_failure "$TEST_CONTAINER $BGP_PEER"

    local chassis="$TEST_CONTAINER"
    local bridge=br-bgp
    local lr=lr-ext
    local ls=ls-ext

    # Reset the FRR peer's running configuration (the test configures it via
    # vtysh, which is additive).
    lxc_exec "$BGP_PEER" "systemctl restart frr"

    # Drop any numbered IPv4 the peer's uplink picked up (tests 2/3 assign a
    # /30 to eth1), so a later unnumbered test starts from a clean interface.
    # The down/up also regenerates the IPv6 link-local (mirrors
    # connect_container_to_network_no_ip).
    lxc_exec "$BGP_PEER" "ip addr flush dev $BGP_CONTAINER_INT_IFACE" || true
    lxc_exec "$BGP_PEER" "ip link set $BGP_CONTAINER_INT_IFACE down" || true
    lxc_exec "$BGP_PEER" "ip link set $BGP_CONTAINER_INT_IFACE up" || true

    # Drop the chassis knobs (idempotent; the test may already have removed
    # them). There is no chassis-wide enable gate to drop.
    for key in microovn-bgp-asn microovn-bgp-router-id microovn-bgp-advertise-table microovn-bgp-import-filter; do
        lxc_exec "$chassis" "microovn.ovs-vsctl remove Open_vSwitch . external-ids $key" || true
    done

    # The bridge and logical router/switch are *externally owned* (the test acts
    # as the owner), so a `disable bgp` would not remove them. Tear them down
    # here so the next test starts clean; deleting the bridge also frees the
    # physical interface that was added to it. The LS is deleted before the LR
    # so the router-type LSP that references the LRP is gone first.
    lxc_exec "$chassis" "microovn.ovs-vsctl --if-exists del-br $bridge" || true
    lxc_exec "$chassis" "microovn.ovs-vsctl remove Open_vSwitch . external-ids ovn-bridge-mappings 2>/dev/null" || true
    lxc_exec "$chassis" "microovn.ovn-nbctl --if-exists ls-del $ls"
    lxc_exec "$chassis" "microovn.ovn-nbctl --if-exists lr-del $lr"

    # Reset any underlay the (hybrid) test enabled, so the next test starts clean.
    lxc_exec "$chassis" "rm -f /var/snap/microovn/common/data/bird/underlay.json" || true
    lxc_exec "$chassis" "snap stop microovn.bird" || true

    # Assert the owner topology is fully gone (mirrors the cleanup assertions in
    # bgp_control_plane.bats).
    run lxc_exec "$chassis" "microovn.ovs-vsctl br-exists $bridge"
    assert_failure

    run lxc_exec "$chassis" "microovn.ovn-nbctl show"
    assert_success
    refute_output --partial "$lr"
    refute_output --partial "$ls"
}

# attach_peer_link_local CONTAINER IFACE
#
# Print the IPv6 link-local address of IFACE on CONTAINER.
attach_peer_link_local() {
    local container=$1; shift
    local iface=$1; shift

    lxc_exec "$container" \
        "ip -6 addr show dev $iface | grep -oE 'fe80::[0-9a-f:]+' | head -1"
}

# attach_peer_link_local_is_set CONTAINER IFACE
attach_peer_link_local_is_set() {
    local container=$1; shift
    local iface=$1; shift
    [ -n "$(attach_peer_link_local "$container" "$iface")" ]
}

# attach_port_name LRP — the redirect LSP name microovn derives for an attachment
# (mirrors attachPortName in microovn/bgp).
attach_port_name() {
    local lrp=$1
    local chassis="$TEST_CONTAINER"
    local ovs
    ovs="mp$(printf '%s' "$lrp" | sha256sum | cut -c1-8)o"
    echo "microovn-bgp-${chassis}-${ovs}"
}

# attach_host_port LRP — the speaker interface name microovn derives for an
# attachment (mirrors attachInterfaces in microovn/bgp). For unnumbered it is a
# single OVS internal port whose link-local is the LRP's (same MAC) — the
# unnumbered session source, and also the dynamic-routing-port-name + mapping key.
attach_host_port() {
    local lrp=$1
    echo "mp$(printf '%s' "$lrp" | sha256sum | cut -c1-8)b"
}

# attach_learn_table LR — the dynamic-routing-vrf-id microovn allocated (or
# respected) on the logical router after attach.
attach_learn_table() {
    local lr=$1
    lxc_exec "$TEST_CONTAINER" "microovn.ovn-nbctl get Logical_Router $lr options:dynamic-routing-vrf-id" \
        | tr -d '"' | tr -d '[:space:]'
}

# interconnect_bridge_exists CONTAINER — the MicroOVN interconnect bridge exists.
interconnect_bridge_exists() {
    local chassis=$1
    lxc_exec "$chassis" "microovn.ovs-vsctl br-exists microovn-ic"
}

# interconnect_bridge_gone CONTAINER — the MicroOVN interconnect bridge was removed.
interconnect_bridge_gone() {
    local chassis=$1
    ! lxc_exec "$chassis" "microovn.ovs-vsctl br-exists microovn-ic"
}

# interconnect_flows_installed CONTAINER — both cookie-scoped forwarding flows are
# present on the interconnect bridge (provider->interconnect + interconnect->provider).
interconnect_flows_installed() {
    local chassis=$1
    lxc_exec "$chassis" \
        "test \"\$(microovn.ovs-ofctl dump-flows microovn-ic | grep -c 'cookie=0x6d6963726f706f63')\" = 2"
}

# attach_redirect_set CONTAINER LRP — routing-protocol-redirect is present.
attach_redirect_set() {
    local container=$1; shift
    local lrp=$1; shift
    [ -n "$(lxc_exec "$container" "microovn.ovn-nbctl get Logical_Router_Port $lrp options:routing-protocol-redirect 2>/dev/null")" ]
}

# attach_redirect_gone CONTAINER LRP — routing-protocol-redirect was removed.
attach_redirect_gone() {
    local container=$1; shift
    local lrp=$1; shift
    ! lxc_exec "$container" "microovn.ovn-nbctl get Logical_Router_Port $lrp options:routing-protocol-redirect"
}

# attach_default_route CONTAINER TABLE — default route present in the VRF table.
attach_default_route() {
    local container=$1; shift
    local table=$1; shift
    lxc_exec "$container" "ip route show table $table | grep -q default"
}

# attach_bgp_established CONTAINER — the attach uplink BGP protocol is Established.
attach_bgp_established() {
    local container=$1; shift
    lxc_exec "$container" \
        "microovn.birdc show protocols all uplink_0_peer_0 | grep -qE 'BGP state:[[:space:]]*Established'"
}

# attach_protocol_established CONTAINER PROTO — the named BIRD protocol is Established.
attach_protocol_established() {
    local container=$1; shift
    local proto=$1; shift
    lxc_exec "$container" \
        "microovn.birdc show protocols all $proto | grep -qE 'BGP state:[[:space:]]*Established'"
}

# attach_bfd_session_up CONTAINER — a BFD session with the peer is Up. BIRD prints
# "show bfd sessions" rows as "<address> <interface> <state> ...", so the state is
# field 3, not field 2.
attach_bfd_session_up() {
    local container=$1; shift
    lxc_exec "$container" \
        "microovn.birdc show bfd sessions | awk '\$1 ~ /^fe80::/ && \$3 == \"Up\"' | grep -q ."
}

# attach_bfd_session_up_addr CONTAINER ADDR — a BFD session with the exact peer
# address ADDR is Up (numbered peering; ADDR is e.g. 10.0.0.2, not a link-local).
attach_bfd_session_up_addr() {
    local container=$1; shift
    local addr=$1; shift
    lxc_exec "$container" \
        "microovn.birdc show bfd sessions | awk -v a=\"$addr\" '\$1 == a && \$3 == \"Up\"' | grep -q ."
}

# attach_default_route_via CONTAINER TABLE ADDR — the VRF default route exists and
# its next hop is ADDR (a numbered IPv4 neighbour).
attach_default_route_via() {
    local container=$1; shift
    local table=$1; shift
    local addr=$1; shift
    lxc_exec "$container" "ip route show table $table | grep -q \"default via $addr\""
}

# attach_route_in_vrf CONTAINER TABLE NETWORK — NETWORK (CIDR) is present in the
# VRF table. Used to prove a more-specific route a peer advertises within a
# listed import-filter aggregate actually reaches the VRF (the `prefix+`
# subnet-inclusive match).
attach_route_in_vrf() {
    local container=$1; shift
    local table=$1; shift
    local network=$1; shift
    lxc_exec "$container" "ip route show table $table | grep -qF \"$network\""
}

# attach_veth_ipv4_count CONTAINER PORT_NAME — prints the number of IPv4 addresses
# on the attachment veth (looked up via dynamic-routing-port-mapping).
attach_veth_ipv4_count() {
    local container=$1; shift
    local port_name=$1; shift
    local iface
    # ovs-vsctl quotes the map value ("att-ext=mpXXXXb"), so strip quotes before
    # splitting on commas and matching the exact entry.
    iface=$(lxc_exec "$container" \
        "microovn.ovs-vsctl get Open_vSwitch . external-ids:dynamic-routing-port-mapping | tr -d '\"' | tr ',' '\n' | grep \"^$port_name=\" | cut -d= -f2")
    lxc_exec "$container" "ip -o addr show dev $iface | grep -c 'inet '"
}

# attach_veth_has_single_ipv4 CONTAINER PORT_NAME — the attachment veth carries
# exactly one IPv4 address (the numbered transit address) and no stale extras.
attach_veth_has_single_ipv4() {
    local container=$1; shift
    local port_name=$1; shift
    [ "$(attach_veth_ipv4_count "$container" "$port_name")" = "1" ]
}

# attach_bird_config_gone CONTAINER — the attach-generated BIRD config was reset.
attach_bird_config_gone() {
    local container=$1; shift
    ! lxc_exec "$container" \
        "grep -q 'Generated by microovn attach mode' /var/snap/microovn/common/data/bird/bird.conf"
}

# attach_bridge_onlink_route CONTAINER BRIDGE PEER — an on-link /32 route to PEER
# is present on BRIDGE in the main table (the bridge-peering numbered mode).
attach_bridge_onlink_route() {
    local container=$1; shift
    local bridge=$1; shift
    local peer=$1; shift
    lxc_exec "$container" "ip route show dev $bridge | grep -qF \"$peer\""
}

# attach_bridge_onlink_route_gone CONTAINER BRIDGE — no on-link /32 peer routes
# remain on BRIDGE after bridge-peering detach.
attach_bridge_onlink_route_gone() {
    local container=$1; shift
    local bridge=$1; shift
    ! lxc_exec "$container" "ip route show dev $bridge | grep -q 'scope link'"
}

# attach_bridge_ipv4_present CONTAINER BRIDGE CIDR — the operator's bridge IPv4
# (declared via netplan/MaaS) is still present after detach; microovn never
# removes the owner's address.
attach_bridge_ipv4_present() {
    local container=$1; shift
    local bridge=$1; shift
    local cidr=$1; shift
    lxc_exec "$container" "ip -o addr show dev $bridge | grep -qF \"$cidr\""
}

# attach_bird_config_underlay_only CONTAINER — the underlay-only render is live
# (and the attach half is gone), i.e. attach teardown re-rendered the underlay.
attach_bird_config_underlay_only() {
    local container=$1; shift
    lxc_exec "$container" \
        "grep -q 'Generated by microovn underlay mode' /var/snap/microovn/common/data/bird/bird.conf && ! grep -q 'Generated by microovn attach mode' /var/snap/microovn/common/data/bird/bird.conf"
}

# bridge_steer_installed CONTAINER BRIDGE — the fabric localnet patch and the
# bridge's steering flows are present: the priority-1000 local-delivery
# exceptions (the bridge's own IPv4/link-local stays local) and the priority-900
# blanket steer that rewrites the FIP frame's destination to the fabric LRP MAC.
bridge_steer_installed() {
    local container=$1; shift
    local bridge=$1; shift
    lxc_exec "$container" \
        "microovn.ovs-vsctl list-ports $bridge | grep -q '^patch-' && \
         microovn.ovs-ofctl dump-flows $bridge | grep -q priority=1000 && \
         microovn.ovs-ofctl dump-flows $bridge | grep -q mod_dl_dst"
}

# bridge_steer_gone CONTAINER BRIDGE — the operator-bridge steering flows
# (including the priority-1000 exceptions and the mod_dl_dst blanket steer) are
# gone from the operator bridge.
bridge_steer_gone() {
    local container=$1; shift
    local bridge=$1; shift
    ! lxc_exec "$container" \
        "microovn.ovs-ofctl dump-flows $bridge | grep -qE 'priority=1000|mod_dl_dst'"
}

# bridge_default_learned CONTAINER — ovn-controller imported the fabric default
# (0.0.0.0/0) BIRD installed in the learn table as a Southbound Learned_Route.
bridge_default_learned() {
    local container=$1; shift
    lxc_exec "$container" \
        "microovn.ovn-sbctl --bare --columns=ip_prefix list Learned_Route | grep -qx '0.0.0.0/0'"
}

# tor_pings PEER IP — the ToR can ping IP (e.g. a floating IP).
tor_pings() {
    local peer=$1; shift
    local ip=$1; shift
    lxc_exec "$peer" "ping -c1 -W2 $ip"
}

# vm_pings CONTAINER IP — the backend VM netns (vm1) can ping IP.
vm_pings() {
    local container=$1; shift
    local ip=$1; shift
    lxc_exec "$container" "ip netns exec vm1 ping -c1 -W2 $ip"
}

bgp_attach_register_test_functions() {
    bats_test_function \
        --description "Attach BIRD to an externally owned router port" \
        -- attach_external_router

    bats_test_function \
        --description "Attach BIRD to an externally owned router port (numbered IPv4)" \
        -- attach_external_router_numbered

    bats_test_function \
        --description "Attach import filter imports a peer-advertised subnet of a listed aggregate" \
        -- attach_external_router_import_filter

    bats_test_function \
        --description "Wire the Neutron interconnect bridge and install its forwarding flows" \
        -- attach_interconnect

    bats_test_function \
        --description "Compose the underlay under an active attach in one BIRD daemon" \
        -- attach_external_router_with_underlay

    bats_test_function \
        --description "Peer BIRD directly on an owner bridge (bridge-peering, numbered)" \
        -- attach_bridge_peering

    bats_test_function \
        --description "Bridge-peering FIP data path: steering, interconnect and ToR<->FIP ping" \
        -- attach_bridge_peering_interconnect

    bats_test_function \
        --description "Unnumbered bridge-peering via the discover sentinel" \
        -- attach_bridge_peering_discover

    bats_test_function \
        --description "Multiple numbered provider VLANs on one bridge" \
        -- attach_bridge_peering_per_vlan

    bats_test_function \
        --description "Attach BIRD to two provider ports on distinct routers (multi-provider)" \
        -- attach_external_router_multiprovider
}

# attach_external_router
#
# Simulates an external topology owner (Neutron/sunbeam/MicroCloud): creates the
# provider bridge and the OVN logical router/switch/ports (with no dynamic-routing
# plumbing — microovn owns that in v2), stamps only the attach marker + peer (no
# chassis-wide gate), then verifies MicroOVN provisions the plumbing and attaches
# BIRD via routing-protocol-redirect, forms an eBGP session with the FRR peer and
# learns the default route. It also proves the advertise-table default (42, the
# Neutron main-router convention; distinct from the learn-table). Finally it
# removes the attach marker and verifies clean
# detach, including restoration of the plumbing it owned.
attach_external_router() {
    local chassis="$TEST_CONTAINER"
    local tor_asn=4200000100
    local host_asn=4210000001
    local router_id=192.0.2.1
    local physnet=extnet
    local bridge=br-bgp
    local lr=lr-ext
    local ls=ls-ext
    local lrp=lrp-ext
    local port_name
    local learn_table

    # Start the FRR peer on the ToR interface.
    echo "# Starting BGP on $BGP_PEER" >&3
    lxc_exec "$BGP_PEER" "ip link set $BGP_CONTAINER_INT_IFACE up"
    wait_until "attach_peer_link_local_is_set $BGP_PEER $BGP_CONTAINER_INT_IFACE" false 30
    frr_start_bgp_unnumbered "$BGP_PEER" "$tor_asn" "$BGP_CONTAINER_INT_IFACE"

    local peer_ll
    peer_ll=$(attach_peer_link_local "$BGP_PEER" "$BGP_CONTAINER_INT_IFACE")
    echo "# ($BGP_PEER) link-local is $peer_ll" >&3

    echo "# ($chassis) Creating externally owned provider bridge and OVN topology" >&3
    # The "owner" creates the provider bridge and wires the physical port into it.
    lxc_exec "$chassis" "microovn.ovs-vsctl add-br $bridge"
    lxc_exec "$chassis" "microovn.ovs-vsctl add-port $bridge $OVN_CONTAINER_INT_IFACE"
    lxc_exec "$chassis" "microovn.ovs-vsctl set Open_vSwitch . external-ids:ovn-bridge-mappings=$physnet:$bridge"

    # The "owner" creates the logical router/switch/ports. The router is pinned
    # to the local chassis and the LRP carries an explicit MAC; the dynamic-routing
    # plumbing (dynamic-routing, vrf-id, maintain-vrf, port-name) is left for
    # MicroOVN to provision.
    lxc_exec "$chassis" \
        "microovn.ovn-nbctl \
            lr-add $lr \
            -- set Logical_Router $lr options:chassis=$chassis \
            -- lrp-add $lr $lrp 02:00:00:00:00:02 \
            -- ls-add $ls \
            -- lsp-add $ls lsp-$lr \
            -- lsp-set-type lsp-$lr router \
            -- lsp-set-options lsp-$lr router-port=$lrp \
            -- lsp-set-addresses lsp-$lr router \
            -- lsp-add $ls lsp-$ls-localnet \
            -- lsp-set-type lsp-$ls-localnet localnet \
            -- lsp-set-options lsp-$ls-localnet network_name=$physnet localnet_learn_fdb=true \
            -- lsp-set-addresses lsp-$ls-localnet unknown"

    echo "# ($chassis) Stamping attach marker and peers (optional knobs pinned)" >&3
    lxc_exec "$chassis" "microovn.ovs-vsctl set Open_vSwitch . external-ids:microovn-bgp-asn=$host_asn"
    lxc_exec "$chassis" "microovn.ovs-vsctl set Open_vSwitch . external-ids:microovn-bgp-router-id=$router_id"
    lxc_exec "$chassis" "microovn.ovn-nbctl set Logical_Router_Port $lrp external_ids:microovn-bgp-attach=true"
    lxc_exec "$chassis" "microovn.ovn-nbctl set Logical_Router_Port $lrp external_ids:microovn-bgp-peers=$tor_asn@$peer_ll"

    echo "# ($chassis) Waiting for the reconciler to attach (next 30s tick)" >&3
    wait_until "attach_redirect_set $chassis $lrp" false 60

    # MicroOVN owns the dynamic-routing plumbing (v2): dynamic-routing=true, a
    # plain learn table (vrf-id 10), no maintain-vrf/VRF, and redistribute=nat.
    # The unnumbered speaker is a single OVS internal port (option-2).
    learn_table=$(attach_learn_table "$lr")
    assert_equal "10" "$learn_table"
    port_name=$(attach_host_port "$lrp")
    lsp_name=$(attach_port_name "$lrp")
    run lxc_exec "$chassis" "microovn.ovn-nbctl get Logical_Router $lr options:dynamic-routing"
    assert_success
    assert_output --regexp '^"?true"?$'
    run lxc_exec "$chassis" "microovn.ovn-nbctl get Logical_Router_Port $lrp options:dynamic-routing-redistribute"
    assert_success
    assert_output --partial "nat"
    run lxc_exec "$chassis" "microovn.ovn-nbctl get Logical_Router_Port $lrp options:dynamic-routing-port-name"
    assert_success
    assert_output --partial "$port_name"
    run lxc_exec "$chassis" "microovn.ovn-nbctl get Logical_Router_Port $lrp options:dynamic-routing-maintain-vrf"
    assert_failure
    run lxc_exec "$chassis" "ip link show dev ovnvrf$learn_table"
    assert_failure

    # The speaker is an OVS internal port on the integration bridge, bound to our
    # redirect LSP via iface-id.
    run lxc_exec "$chassis" "microovn.ovs-vsctl get Interface $port_name type"
    assert_success
    assert_output --partial "internal"
    run lxc_exec "$chassis" "microovn.ovs-vsctl get Interface $port_name external_ids:iface-id"
    assert_success
    assert_output --partial "$lsp_name"

    # routing-protocols must be exactly BGP,BFD while attached so OVN redirects
    # both BGP and BFD to the attachment.
    run lxc_exec "$chassis" "microovn.ovn-nbctl get Logical_Router_Port $lrp options:routing-protocols"
    assert_success
    assert_output --regexp '^"?BGP,BFD"?$'

    # dynamic-routing-port-mapping must record the speaker.
    run lxc_exec "$chassis" "microovn.ovs-vsctl get Open_vSwitch . external-ids:dynamic-routing-port-mapping"
    assert_success
    assert_output --partial "$port_name="

    # The rendered attach BIRD config must be live (uplink protocol present).
    run lxc_exec "$chassis" "microovn.birdc show protocols | grep -c uplink_0_peer_0"
    assert_success
    assert_output 1

    # The live attach BIRD config must carry the BFD stub and passive BFD so the
    # peer's BFD is answered once it initiates (FRR is configured with bfd on).
    run lxc_exec "$chassis" \
        "grep -q 'protocol bfd' /var/snap/microovn/common/data/bird/bird.conf && grep -q 'passive yes' /var/snap/microovn/common/data/bird/bird.conf"
    assert_success

    echo "# ($chassis) Waiting on established BGP with $BGP_PEER" >&3
    wait_until "attach_bgp_established $chassis" false 60

    echo "# ($chassis) Waiting on BFD session with $BGP_PEER" >&3
    wait_until "attach_bfd_session_up $chassis" false 60

    echo "# ($chassis) Waiting on default route learned into the OVN VRF" >&3
    wait_until "attach_default_route $chassis $learn_table" false 60

    # Prove the advertise/export path with the DEFAULT advertise-table (42, the
    # Neutron main-router convention): drop a chassis-local /32 with a kernel
    # metric into the advertise table and assert BIRD advertises it to the FRR
    # peer. This is distinct from the learn-table (the VRF the default lands in).
    local advertise_table=42
    local advertised_ip=172.16.99.99
    echo "# ($chassis) Writing $advertised_ip/32 into advertise table $advertise_table" >&3
    lxc_exec "$chassis" "ip route add $advertised_ip/32 dev lo table $advertise_table metric 50"

    echo "# ($BGP_PEER) Waiting to receive $advertised_ip/32 over BGP" >&3
    wait_until "container_has_ipv4_route $BGP_PEER $advertised_ip $BGP_CONTAINER_INT_IFACE" false 60
    # The ToR must see the FIP next-hop as the LRP link-local (the internal port
    # shares the LRP MAC, so its EUI-64 link-local is the LRP's).
    wait_until "frr_nexthop_is $BGP_PEER $advertised_ip fe80::ff:fe00:2" false 60
    lxc_exec "$chassis" "ip route del $advertised_ip/32 table $advertise_table"

    echo "# ($chassis) Removing the attach marker to detach" >&3
    lxc_exec "$chassis" "microovn.ovn-nbctl remove Logical_Router_Port $lrp external_ids microovn-bgp-attach"

    echo "# ($chassis) Waiting for the reconciler to detach (next 30s tick)" >&3
    wait_until "attach_redirect_gone $chassis $lrp" false 60

    # Marker removal goes through the len(targets)==0 detach branch: the owned
    # port is detached and BIRD is stopped + its attach config reset.
    wait_until "attach_bird_config_gone $chassis" false 30

    # routing-protocols is restored to the owner's original (unset here).
    run lxc_exec "$chassis" "microovn.ovn-nbctl get Logical_Router_Port $lrp options:routing-protocols"
    assert_failure

    # The dynamic-routing plumbing microovn owned is restored too (unset).
    run lxc_exec "$chassis" "microovn.ovn-nbctl get Logical_Router $lr options:dynamic-routing"
    assert_failure
    run lxc_exec "$chassis" "microovn.ovn-nbctl get Logical_Router $lr options:dynamic-routing-vrf-id"
    assert_failure
    run lxc_exec "$chassis" "microovn.ovn-nbctl get Logical_Router_Port $lrp options:dynamic-routing-maintain-vrf"
    assert_failure
    run lxc_exec "$chassis" "microovn.ovn-nbctl get Logical_Router_Port $lrp options:dynamic-routing-redistribute"
    assert_failure
    run lxc_exec "$chassis" "microovn.ovn-nbctl get Logical_Router_Port $lrp options:dynamic-routing-port-name"
    assert_failure

    # The attachment is torn down without touching the external topology.
    run lxc_exec "$chassis" "microovn.ovs-vsctl get Open_vSwitch . external-ids:dynamic-routing-port-mapping"
    assert_failure

    run lxc_exec "$chassis" "microovn.ovn-nbctl get Logical_Router_Port $lrp mac"
    assert_success
    assert_output --partial '02:00:00:00:00:02'
}

# attach_external_router_numbered
#
# Same shape as attach_external_router, but the uplink is *numbered*: the LRP
# carries a transit IPv4 in its `networks` (10.0.0.1/30) and the peer is an IPv4
# address (10.0.0.2) inside that network. Verifies the numbered path end-to-end:
# microovn provisions the plumbing, the veth gets exactly one IPv4, BGP
# establishes, BFD comes up against the IPv4 neighbour, the default is learned via
# an IPv4 next hop, the advertised /32 (default advertise-table 42, distinct
# from the learn-table) reaches FRR, and detach restores the plumbing.
attach_external_router_numbered() {
    local chassis="$TEST_CONTAINER"
    local tor_asn=4200000100
    local host_asn=4210000001
    local router_id=192.0.2.1
    local physnet=extnet
    local bridge=br-bgp
    local lr=lr-ext
    local ls=ls-ext
    local lrp=lrp-ext
    local port_name
    local learn_table
    local transit_host=10.0.0.1
    local transit_peer=10.0.0.2

    # Start the FRR peer on the ToR interface with a numbered IPv4 address.
    echo "# Starting numbered BGP on $BGP_PEER" >&3
    lxc_exec "$BGP_PEER" "ip link set $BGP_CONTAINER_INT_IFACE up"
    frr_start_bgp_numbered "$BGP_PEER" "$tor_asn" "$BGP_CONTAINER_INT_IFACE" "$transit_peer/30" "$transit_host"

    echo "# ($chassis) Creating externally owned provider bridge and OVN topology" >&3
    lxc_exec "$chassis" "microovn.ovs-vsctl add-br $bridge"
    lxc_exec "$chassis" "microovn.ovs-vsctl add-port $bridge $OVN_CONTAINER_INT_IFACE"
    lxc_exec "$chassis" "microovn.ovs-vsctl set Open_vSwitch . external-ids:ovn-bridge-mappings=$physnet:$bridge"

    # The "owner" creates the numbered router/switch/ports: the LRP carries a
    # transit IPv4 (10.0.0.1/30) in its networks and an explicit MAC; the
    # dynamic-routing plumbing is left for microovn.
    lxc_exec "$chassis" \
        "microovn.ovn-nbctl \
            lr-add $lr \
            -- set Logical_Router $lr options:chassis=$chassis \
            -- lrp-add $lr $lrp 02:00:00:00:00:02 $transit_host/30 \
            -- ls-add $ls \
            -- lsp-add $ls lsp-$lr \
            -- lsp-set-type lsp-$lr router \
            -- lsp-set-options lsp-$lr router-port=$lrp \
            -- lsp-set-addresses lsp-$lr router \
            -- lsp-add $ls lsp-$ls-localnet \
            -- lsp-set-type lsp-$ls-localnet localnet \
            -- lsp-set-options lsp-$ls-localnet network_name=$physnet localnet_learn_fdb=true \
            -- lsp-set-addresses lsp-$ls-localnet unknown"

    echo "# ($chassis) Stamping attach marker and peers (optional knobs pinned)" >&3
    lxc_exec "$chassis" "microovn.ovs-vsctl set Open_vSwitch . external-ids:microovn-bgp-asn=$host_asn"
    lxc_exec "$chassis" "microovn.ovs-vsctl set Open_vSwitch . external-ids:microovn-bgp-router-id=$router_id"
    lxc_exec "$chassis" "microovn.ovn-nbctl set Logical_Router_Port $lrp external_ids:microovn-bgp-attach=true"
    lxc_exec "$chassis" "microovn.ovn-nbctl set Logical_Router_Port $lrp external_ids:microovn-bgp-peers=$tor_asn@$transit_peer"

    echo "# ($chassis) Waiting for the reconciler to attach (next 30s tick)" >&3
    wait_until "attach_redirect_set $chassis $lrp" false 60

    # MicroOVN owns the plumbing; discover the learn-table (defaults to 10) +
    # compute the port-name.
    learn_table=$(attach_learn_table "$lr")
    assert_equal "10" "$learn_table"
    port_name=$(attach_port_name "$lrp")

    # routing-protocols must be exactly BGP,BFD while attached.
    run lxc_exec "$chassis" "microovn.ovn-nbctl get Logical_Router_Port $lrp options:routing-protocols"
    assert_success
    assert_output --regexp '^"?BGP,BFD"?$'

    # The rendered attach BIRD config must be live and numbered (local + neighbor).
    run lxc_exec "$chassis" "microovn.birdc show protocols | grep -c uplink_0_peer_0"
    assert_success
    assert_output 1
    run lxc_exec "$chassis" \
        "grep -q 'local $transit_host;' /var/snap/microovn/common/data/bird/bird.conf && grep -q 'neighbor $transit_peer as $tor_asn;' /var/snap/microovn/common/data/bird/bird.conf"
    assert_success

    # The veth carries exactly one IPv4 address (the transit host address).
    wait_until "attach_veth_has_single_ipv4 $chassis $port_name" false 30

    echo "# ($chassis) Waiting on established BGP with $BGP_PEER" >&3
    wait_until "attach_bgp_established $chassis" false 60

    echo "# ($chassis) Waiting on BFD session with $BGP_PEER ($transit_peer)" >&3
    wait_until "attach_bfd_session_up_addr $chassis $transit_peer" false 60

    echo "# ($chassis) Waiting on default route learned via $transit_peer in the OVN VRF" >&3
    wait_until "attach_default_route_via $chassis $learn_table $transit_peer" false 60

    # Prove the advertise/export path over the numbered uplink with the DEFAULT
    # advertise-table (42, the Neutron main-router convention; distinct from the
    # learn-table).
    local advertise_table=42
    local advertised_ip=172.16.99.99
    echo "# ($chassis) Writing $advertised_ip/32 into advertise table $advertise_table" >&3
    lxc_exec "$chassis" "ip route add $advertised_ip/32 dev lo table $advertise_table metric 50"

    echo "# ($BGP_PEER) Waiting to receive $advertised_ip/32 over BGP" >&3
    wait_until "container_has_ipv4_route $BGP_PEER $advertised_ip $BGP_CONTAINER_INT_IFACE" false 60
    lxc_exec "$chassis" "ip route del $advertised_ip/32 table $advertise_table"

    echo "# ($chassis) Removing the attach marker to detach" >&3
    lxc_exec "$chassis" "microovn.ovn-nbctl remove Logical_Router_Port $lrp external_ids microovn-bgp-attach"

    echo "# ($chassis) Waiting for the reconciler to detach (next 30s tick)" >&3
    wait_until "attach_redirect_gone $chassis $lrp" false 60
    wait_until "attach_bird_config_gone $chassis" false 30

    # routing-protocols is restored to the owner's original (unset here).
    run lxc_exec "$chassis" "microovn.ovn-nbctl get Logical_Router_Port $lrp options:routing-protocols"
    assert_failure

    # The dynamic-routing plumbing microovn owned is restored too (unset).
    run lxc_exec "$chassis" "microovn.ovn-nbctl get Logical_Router $lr options:dynamic-routing"
    assert_failure
    run lxc_exec "$chassis" "microovn.ovn-nbctl get Logical_Router $lr options:dynamic-routing-vrf-id"
    assert_failure
    run lxc_exec "$chassis" "microovn.ovn-nbctl get Logical_Router_Port $lrp options:dynamic-routing-maintain-vrf"
    assert_failure
    run lxc_exec "$chassis" "microovn.ovn-nbctl get Logical_Router_Port $lrp options:dynamic-routing-port-name"
    assert_failure

    # The LRP keeps its own transit IPv4 (external topology untouched).
    run lxc_exec "$chassis" "microovn.ovn-nbctl get Logical_Router_Port $lrp networks"
    assert_success
    assert_output --partial "$transit_host/30"
}

# attach_external_router_import_filter
#
# Same numbered shape as attach_external_router_numbered, but sets
# microovn-bgp-import-filter to an aggregate (172.0.0.0/8) and has the FRR peer
# advertise a more-specific /24 within it (172.16.0.0/24). Verifies the
# subnet-inclusive import: the /24 must reach the OVN VRF, which only happens if
# the listed aggregate is rendered with BIRD's `prefix+` form (an exact-match
# render would drop the /24). It also exercises the explicit owner-set
# advertise-table override (a table distinct from the learn-table).
attach_external_router_import_filter() {
    local chassis="$TEST_CONTAINER"
    local tor_asn=4200000100
    local host_asn=4210000001
    local router_id=192.0.2.1
    local advert_table=100
    local physnet=extnet
    local bridge=br-bgp
    local lr=lr-ext
    local ls=ls-ext
    local lrp=lrp-ext
    local learn_table
    local transit_host=10.0.0.1
    local transit_peer=10.0.0.2
    local import_filter=172.0.0.0/8
    local import_network=172.16.0.0/24

    # Start the FRR peer on the ToR interface with a numbered IPv4 address, and
    # make it originate the default route plus a /24 within the import-filter
    # aggregate.
    echo "# Starting numbered BGP on $BGP_PEER" >&3
    lxc_exec "$BGP_PEER" "ip link set $BGP_CONTAINER_INT_IFACE up"
    frr_start_bgp_numbered "$BGP_PEER" "$tor_asn" "$BGP_CONTAINER_INT_IFACE" "$transit_peer/30" "$transit_host"
    frr_advertise_network "$BGP_PEER" "$tor_asn" "$import_network"

    echo "# ($chassis) Creating externally owned provider bridge and OVN topology" >&3
    lxc_exec "$chassis" "microovn.ovs-vsctl add-br $bridge"
    lxc_exec "$chassis" "microovn.ovs-vsctl add-port $bridge $OVN_CONTAINER_INT_IFACE"
    lxc_exec "$chassis" "microovn.ovs-vsctl set Open_vSwitch . external-ids:ovn-bridge-mappings=$physnet:$bridge"

    # The "owner" creates the numbered router/switch/ports with a transit IPv4 in
    # the LRP networks; the dynamic-routing plumbing is left for microovn.
    lxc_exec "$chassis" \
        "microovn.ovn-nbctl \
            lr-add $lr \
            -- set Logical_Router $lr options:chassis=$chassis \
            -- lrp-add $lr $lrp 02:00:00:00:00:02 $transit_host/30 \
            -- ls-add $ls \
            -- lsp-add $ls lsp-$lr \
            -- lsp-set-type lsp-$lr router \
            -- lsp-set-options lsp-$lr router-port=$lrp \
            -- lsp-set-addresses lsp-$lr router \
            -- lsp-add $ls lsp-$ls-localnet \
            -- lsp-set-type lsp-$ls-localnet localnet \
            -- lsp-set-options lsp-$ls-localnet network_name=$physnet localnet_learn_fdb=true \
            -- lsp-set-addresses lsp-$ls-localnet unknown"

    echo "# ($chassis) Stamping attach marker and peers (explicit advertise-table override + import filter)" >&3
    lxc_exec "$chassis" "microovn.ovs-vsctl set Open_vSwitch . external-ids:microovn-bgp-asn=$host_asn"
    lxc_exec "$chassis" "microovn.ovs-vsctl set Open_vSwitch . external-ids:microovn-bgp-router-id=$router_id"
    lxc_exec "$chassis" "microovn.ovs-vsctl set Open_vSwitch . external-ids:microovn-bgp-advertise-table=$advert_table"
    lxc_exec "$chassis" "microovn.ovs-vsctl set Open_vSwitch . external-ids:microovn-bgp-import-filter=$import_filter"
    lxc_exec "$chassis" "microovn.ovn-nbctl set Logical_Router_Port $lrp external_ids:microovn-bgp-attach=true"
    lxc_exec "$chassis" "microovn.ovn-nbctl set Logical_Router_Port $lrp external_ids:microovn-bgp-peers=$tor_asn@$transit_peer"

    echo "# ($chassis) Waiting for the reconciler to attach (next 30s tick)" >&3
    wait_until "attach_redirect_set $chassis $lrp" false 60

    # MicroOVN defaults the learn-table (vrf-id) to 10 even when the
    # advertise-table is overridden to a distinct value.
    learn_table=$(attach_learn_table "$lr")
    assert_equal "10" "$learn_table"

    # The rendered attach BIRD config must carry the subnet-inclusive (`+=`)
    # import filter for the listed aggregate.
    run lxc_exec "$chassis" \
        "grep -q 'net ~ \\[ 172.0.0.0/8+ \\]' /var/snap/microovn/common/data/bird/bird.conf"
    assert_success

    echo "# ($chassis) Waiting on established BGP with $BGP_PEER" >&3
    wait_until "attach_bgp_established $chassis" false 60

    echo "# ($chassis) Waiting on default route learned via $transit_peer in the OVN VRF" >&3
    wait_until "attach_default_route_via $chassis $learn_table $transit_peer" false 60

    # The import filter must import the peer-advertised /24 within the listed /8
    # into the VRF (proves the `prefix+` subnet-inclusive match end-to-end).
    echo "# ($chassis) Waiting on $import_network learned into the OVN VRF" >&3
    wait_until "attach_route_in_vrf $chassis $learn_table $import_network" false 60

    # Prove the export path over a DISTINCT owner-set advertise-table: drop a
    # /32 into table advert_table (not the learn-table) and assert BIRD
    # advertises it to the FRR peer. This is the v1 advertise!=learn branch.
    local advertised_ip=172.16.99.99
    echo "# ($chassis) Writing $advertised_ip/32 into advertise-table $advert_table" >&3
    lxc_exec "$chassis" "ip route add $advertised_ip/32 dev lo table $advert_table metric 50"

    echo "# ($BGP_PEER) Waiting to receive $advertised_ip/32 over BGP" >&3
    wait_until "container_has_ipv4_route $BGP_PEER $advertised_ip $BGP_CONTAINER_INT_IFACE" false 60
    lxc_exec "$chassis" "ip route del $advertised_ip/32 table $advert_table"

    echo "# ($chassis) Removing the attach marker to detach" >&3
    lxc_exec "$chassis" "microovn.ovn-nbctl remove Logical_Router_Port $lrp external_ids microovn-bgp-attach"

    echo "# ($chassis) Waiting for the reconciler to detach (next 30s tick)" >&3
    wait_until "attach_redirect_gone $chassis $lrp" false 60
    wait_until "attach_bird_config_gone $chassis" false 30

    run lxc_exec "$chassis" "microovn.ovn-nbctl get Logical_Router_Port $lrp options:routing-protocols"
    assert_failure

    # The dynamic-routing plumbing microovn owned is restored too (unset).
    run lxc_exec "$chassis" "microovn.ovn-nbctl get Logical_Router $lr options:dynamic-routing"
    assert_failure
    run lxc_exec "$chassis" "microovn.ovn-nbctl get Logical_Router $lr options:dynamic-routing-vrf-id"
    assert_failure
    run lxc_exec "$chassis" "microovn.ovn-nbctl get Logical_Router_Port $lrp options:dynamic-routing-maintain-vrf"
    assert_failure
    run lxc_exec "$chassis" "microovn.ovn-nbctl get Logical_Router_Port $lrp options:dynamic-routing-port-name"
    assert_failure
}

# attach_external_router_with_underlay
#
# Hybrid case: an externally owned router (attach) AND a structured fabric underlay
# running in the SAME BIRD daemon. Mirrors attach_external_router for the attach half,
# then additionally drives `microovn enable bird --uplink eth2` over a second fabric
# network (eth2, distinct from the eth1 provider port). Asserts the composed attach+
# underlay render is live: both the attach uplink (uplink_0_peer_0) and the spawned
# underlay session (underlay_0_peer_1) are Established in the one daemon, and clean
# detach leaves the underlay half rendered (underlay-aware teardown).
attach_external_router_with_underlay() {
    local chassis="$TEST_CONTAINER"
    local tor_asn=4200000100
    local host_asn=4210000001
    local router_id=192.0.2.1
    local underlay_asn=4200000006
    local underlay_router_id=0.0.0.6
    local physnet=extnet
    local bridge=br-bgp
    local lr=lr-ext
    local ls=ls-ext
    local lrp=lrp-ext

    # The FRR peer runs two unnumbered sessions: the attach provider (eth1) and
    # the underlay fabric (eth2), and sends RAs on the fabric so the node's
    # radv router-discovery learns the fabric link-local.
    lxc_exec "$BGP_PEER" "ip link set $BGP_CONTAINER_INT_IFACE up"
    lxc_exec "$BGP_PEER" "ip link set $BGP_FABRIC_INT_IFACE up"
    wait_until "attach_peer_link_local_is_set $BGP_PEER $BGP_CONTAINER_INT_IFACE" false 30
    wait_until "attach_peer_link_local_is_set $BGP_PEER $BGP_FABRIC_INT_IFACE" false 30
    frr_start_bgp_unnumbered "$BGP_PEER" "$tor_asn" "$BGP_CONTAINER_INT_IFACE" "$BGP_FABRIC_INT_IFACE"
    frr_send_ra "$BGP_PEER" "$BGP_FABRIC_INT_IFACE" "2001:db8:ef::/64"

    echo "# ($chassis) Creating externally owned provider bridge and OVN topology" >&3
    lxc_exec "$chassis" "microovn.ovs-vsctl add-br $bridge"
    lxc_exec "$chassis" "microovn.ovs-vsctl add-port $bridge $OVN_CONTAINER_INT_IFACE"
    lxc_exec "$chassis" "microovn.ovs-vsctl set Open_vSwitch . external-ids:ovn-bridge-mappings=$physnet:$bridge"

    # The "owner" creates the router/switch/ports; microovn owns the plumbing.
    lxc_exec "$chassis" \
        "microovn.ovn-nbctl \
            lr-add $lr \
            -- set Logical_Router $lr options:chassis=$chassis \
            -- lrp-add $lr $lrp 02:00:00:00:00:02 \
            -- ls-add $ls \
            -- lsp-add $ls lsp-$lr \
            -- lsp-set-type lsp-$lr router \
            -- lsp-set-options lsp-$lr router-port=$lrp \
            -- lsp-set-addresses lsp-$lr router \
            -- lsp-add $ls lsp-$ls-localnet \
            -- lsp-set-type lsp-$ls-localnet localnet \
            -- lsp-set-options lsp-$ls-localnet network_name=$physnet localnet_learn_fdb=true \
            -- lsp-set-addresses lsp-$ls-localnet unknown"

    local peer_ll
    peer_ll=$(attach_peer_link_local "$BGP_PEER" "$BGP_CONTAINER_INT_IFACE")

    echo "# ($chassis) Stamping attach markers and peers" >&3
    lxc_exec "$chassis" "microovn.ovs-vsctl set Open_vSwitch . external-ids:microovn-bgp-asn=$host_asn"
    lxc_exec "$chassis" "microovn.ovs-vsctl set Open_vSwitch . external-ids:microovn-bgp-router-id=$router_id"
    lxc_exec "$chassis" "microovn.ovn-nbctl set Logical_Router_Port $lrp external_ids:microovn-bgp-attach=true"
    lxc_exec "$chassis" "microovn.ovn-nbctl set Logical_Router_Port $lrp external_ids:microovn-bgp-peers=$tor_asn@$peer_ll"

    echo "# ($chassis) Waiting for the reconciler to attach" >&3
    wait_until "attach_redirect_set $chassis $lrp" false 60

    # Bring the fabric uplink up and enable the underlay; attach is already
    # active, so EnableBird triggers a reconcile that composes both halves.
    lxc_exec "$chassis" "ip link set $OVN_FABRIC_INT_IFACE up"
    wait_until "attach_peer_link_local_is_set $chassis $OVN_FABRIC_INT_IFACE" false 30
    run lxc_exec "$chassis" \
        "microovn enable bird --uplink $OVN_FABRIC_INT_IFACE --config asn=$underlay_asn --config router_id=$underlay_router_id"
    assert_success

    echo "# ($chassis) Waiting for the composed attach + underlay sessions" >&3
    wait_until "attach_bgp_established $chassis" false 60
    wait_until "attach_protocol_established $chassis underlay_0_peer_1" false 60

    # The composed render carries both halves in one bird.conf.
    run lxc_exec "$chassis" \
        "grep -q 'Generated by microovn attach mode' /var/snap/microovn/common/data/bird/bird.conf && grep -q 'protocol bgp underlay_0' /var/snap/microovn/common/data/bird/bird.conf && grep -q 'router discovery yes' /var/snap/microovn/common/data/bird/bird.conf"
    assert_success

    echo "# ($chassis) Removing the attach marker to detach (underlay must survive)" >&3
    lxc_exec "$chassis" "microovn.ovn-nbctl remove Logical_Router_Port $lrp external_ids microovn-bgp-attach"
    wait_until "attach_redirect_gone $chassis $lrp" false 60

    # Attach tore down; the reconciler re-renders the underlay-only config, and
    # the underlay session stays up.
    wait_until "attach_bird_config_underlay_only $chassis" false 30
    wait_until "attach_protocol_established $chassis underlay_0_peer_1" false 60
}

# attach_bridge_peering
#
# The bridge-peering datapath ("numbered under Neutron"): the operator declares
# an OVS bridge holding the physical NIC, an IPv4 (/32), and the
# microovn-bgp-peers external-id; the LRP is addressless and carries only the
# owner-set options:dynamic-routing-port-name. MicroOVN runs BIRD directly on the
# bridge (main namespace, no veth/redirect/VRF), peers with the ToR on-link
# (`onlink yes` + an on-link /32 route), and publishes the learned default into
# the dynamic-routing learn table (10). Verifies BGP + the learned route in
# table 10, then a clean detach on external-id removal.
attach_bridge_peering() {
    local chassis="$TEST_CONTAINER"
    local tor_asn=4200000100
    local host_asn=4210000001
    local router_id=192.0.2.1
    local bridge=br-bgp
    local lr=lr-ext
    local lrp=lrp-ext
    local learn_table
    local transit_host=10.0.0.1
    local transit_peer=10.0.0.2

    # ToR: numbered IPv4 peer. The ToR carries 10.0.0.2/30 (so it can route
    # 10.0.0.1); the chassis bridge carries only a /32 and reaches the peer via
    # the on-link host route, which is the asymmetric p2p shape of this mode.
    echo "# Starting numbered BGP on $BGP_PEER" >&3
    lxc_exec "$BGP_PEER" "ip link set $BGP_CONTAINER_INT_IFACE up"
    frr_start_bgp_numbered "$BGP_PEER" "$tor_asn" "$BGP_CONTAINER_INT_IFACE" "$transit_peer/30" "$transit_host"

    echo "# ($chassis) Creating the owner peering bridge (IPv4 + peers external-id)" >&3
    lxc_exec "$chassis" "microovn.ovs-vsctl add-br $bridge"
    lxc_exec "$chassis" "microovn.ovs-vsctl add-port $bridge $OVN_CONTAINER_INT_IFACE"
    lxc_exec "$chassis" "ip addr add $transit_host/32 dev $bridge"
    lxc_exec "$chassis" "microovn.ovs-vsctl set bridge $bridge external-ids:microovn-bgp-peers=$tor_asn@$transit_peer"

    echo "# ($chassis) Creating the addressless anchor LRP (owner-set dynamic-routing-port-name)" >&3
    # The LRP is addressless (no networks) and carries the owner-set
    # dynamic-routing-port-name matching the bridge; the dynamic-routing
    # plumbing (dynamic-routing, vrf-id) is left for microovn.
    lxc_exec "$chassis" \
        "microovn.ovn-nbctl \
            lr-add $lr \
            -- set Logical_Router $lr options:chassis=$chassis \
            -- lrp-add $lr $lrp 02:00:00:00:00:02 \
            -- set Logical_Router_Port $lrp options:dynamic-routing-port-name=$bridge"

    echo "# ($chassis) Stamping chassis knobs" >&3
    lxc_exec "$chassis" "microovn.ovs-vsctl set Open_vSwitch . external-ids:microovn-bgp-asn=$host_asn"
    lxc_exec "$chassis" "microovn.ovs-vsctl set Open_vSwitch . external-ids:microovn-bgp-router-id=$router_id"

    echo "# ($chassis) Waiting for the reconciler to peer on the bridge (next 30s tick)" >&3
    wait_until "attach_bridge_onlink_route $chassis $bridge $transit_peer" false 60

    # MicroOVN owns the dynamic-routing plumbing: dynamic-routing + a default
    # vrf-id (10). No maintain-vrf/redirect/port-name ownership: the port-name is
    # owner-set and there is no VRF.
    learn_table=$(attach_learn_table "$lr")
    assert_equal "10" "$learn_table"
    run lxc_exec "$chassis" "microovn.ovn-nbctl get Logical_Router $lr options:dynamic-routing"
    assert_success
    assert_output --regexp '^"?true"?$'
    run lxc_exec "$chassis" "microovn.ovn-nbctl get Logical_Router_Port $lrp options:dynamic-routing-maintain-vrf"
    assert_failure

    # The chassis-local port-mapping ties the port-name to the bridge.
    run lxc_exec "$chassis" "microovn.ovs-vsctl get Open_vSwitch . external-ids:dynamic-routing-port-mapping"
    assert_success
    assert_output --partial "$bridge=$bridge"

    # The live BIRD config is on-link numbered on the bridge (no vrf directive).
    run lxc_exec "$chassis" \
        "grep -q 'local $transit_host;' /var/snap/microovn/common/data/bird/bird.conf && grep -q 'neighbor $transit_peer as $tor_asn;' /var/snap/microovn/common/data/bird/bird.conf && grep -q 'onlink yes;' /var/snap/microovn/common/data/bird/bird.conf && grep -q 'interface \"$bridge\";' /var/snap/microovn/common/data/bird/bird.conf"
    assert_success
    run lxc_exec "$chassis" "grep -q 'vrf ' /var/snap/microovn/common/data/bird/bird.conf"
    assert_failure

    echo "# ($chassis) Waiting on established BGP with $BGP_PEER" >&3
    wait_until "attach_bgp_established $chassis" false 60

    echo "# ($chassis) Waiting on default route learned into the learn table $learn_table" >&3
    wait_until "attach_default_route $chassis $learn_table" false 60

    # Prove the advertise/export path over the default advertise-table (42),
    # distinct from the learn table: drop a chassis-local /32 and assert BIRD
    # advertises it to the FRR peer.
    local advertised_ip=172.16.99.99
    echo "# ($chassis) Writing $advertised_ip/32 into advertise table 42" >&3
    lxc_exec "$chassis" "ip route add $advertised_ip/32 dev lo table 42 metric 50"
    echo "# ($BGP_PEER) Waiting to receive $advertised_ip/32 over BGP" >&3
    wait_until "container_has_ipv4_route $BGP_PEER $advertised_ip $BGP_CONTAINER_INT_IFACE" false 60
    lxc_exec "$chassis" "ip route del $advertised_ip/32 table 42"

    echo "# ($chassis) Removing the bridge peers intent to detach" >&3
    lxc_exec "$chassis" "microovn.ovs-vsctl remove bridge $bridge external-ids microovn-bgp-peers"

    echo "# ($chassis) Waiting for the reconciler to detach (next 30s tick)" >&3
    wait_until "attach_bridge_onlink_route_gone $chassis $bridge" false 60
    wait_until "attach_bird_config_gone $chassis" false 30

    # The operator's bridge IPv4 (netplan/MaaS) survives detach: microovn removes
    # only the on-link peer route it added, never the owner's address.
    attach_bridge_ipv4_present "$chassis" "$bridge" "$transit_host/32"

    # The dynamic-routing plumbing microovn owned is restored too (unset).
    run lxc_exec "$chassis" "microovn.ovn-nbctl get Logical_Router $lr options:dynamic-routing"
    assert_failure
    run lxc_exec "$chassis" "microovn.ovn-nbctl get Logical_Router $lr options:dynamic-routing-vrf-id"
    assert_failure

    # The port-mapping entry is gone; the owner-set port-name is left untouched.
    run lxc_exec "$chassis" "microovn.ovs-vsctl get Open_vSwitch . external-ids:dynamic-routing-port-mapping"
    assert_failure
    run lxc_exec "$chassis" "microovn.ovn-nbctl get Logical_Router_Port $lrp options:dynamic-routing-port-name"
    assert_success
    assert_output --partial "$bridge"
}

# attach_bridge_peering_interconnect
#
# Combines the bridge-peering datapath and the Neutron interconnect topology so
# the steering path (which neither attach_bridge_peering nor attach_interconnect
# exercises on its own) is covered end-to-end:
#   - the numbered bridge-peering setup from attach_bridge_peering (a br-bgp
#     bridge holding the NIC + 10.0.0.1/32 + microovn-bgp-peers, an addressless
#     anchor LRP with owner-set dynamic-routing-port-name=br-bgp), a fabric
#     logical switch whose localnet is on the fabric physnet (extnet) so
#     ovn-controller patches the fabric localnet onto br-bgp, AND
#   - the Neutron Core OVN BGP interconnect topology from attach_interconnect
#     (flat provider switch, interconnect switch on the same provider physnet,
#     bgp-lr-main with its interconnect-port MAC).
# MicroOVN must then: peer BIRD on the bridge, learn the default into table 10,
# create the NIC-less interconnect bridge under the provider physnet (and keep
# the fabric physnet -> br-bgp entry), install the two localnet-to-localnet flows,
# AND install the fabric-localnet-patch steering flows on br-bgp: the
# priority-1000 local-delivery exceptions (so the bridge's own IPv4/BGP is not
# steered away) plus the priority-900 blanket steer that rewrites the FIP frame's
# destination to the fabric LRP MAC. Detach on external-id removal must remove
# the steering and tear the interconnect bridge down.
attach_bridge_peering_interconnect() {
    local chassis="$TEST_CONTAINER"
    local tor_asn=4200000100
    local host_asn=4210000001
    local router_id=192.0.2.1
    local physnet=extnet
    local provider_physnet=provnet1
    local bridge=br-bgp
    local lr=lr-ext
    local lrp=lrp-ext
    local learn_table
    local transit_host=10.0.0.1
    local transit_peer=10.0.0.2
    local fip=203.0.113.10
    local tor_behind=198.51.100.1
    local peer_chassis_ip=10.200.0.2
    local peer_main_ip=10.200.0.1

    # Interconnect topology names (deliberately NOT Neutron-named: the resolver
    # discovers the interconnect by graph + the microovn-bgp-provider marker, not
    # by any name convention).
    local provider_switch=flat-provider-sw
    local provider_localnet=flat-provider-localnet
    local ic_switch=interconnect-sw
    local ic_localnet=interconnect-sw-localnet
    local ic_lrp=bgp-lr-main-ic-lrp
    local ic_mac=02:00:00:00:00:01
    local provider_lrp=bgp-lr-main-provider-lrp
    local provider_lsp=bgp-lsp-flat-provider-sw-to-bgp-lr-main
    local fabric_switch=ls-fabric
    local fabric_localnet=fabric-region-localnet

    # ToR: numbered IPv4 peer (same asymmetric p2p shape as attach_bridge_peering).
    echo "# Starting numbered BGP on $BGP_PEER" >&3
    lxc_exec "$BGP_PEER" "ip link set $BGP_CONTAINER_INT_IFACE up"
    frr_start_bgp_numbered "$BGP_PEER" "$tor_asn" "$BGP_CONTAINER_INT_IFACE" "$transit_peer/30" "$transit_host"

    echo "# ($chassis) Creating the owner peering bridge (IPv4 + peers external-id)" >&3
    lxc_exec "$chassis" "microovn.ovs-vsctl add-br $bridge"
    lxc_exec "$chassis" "microovn.ovs-vsctl add-port $bridge $OVN_CONTAINER_INT_IFACE"
    lxc_exec "$chassis" "ip addr add $transit_host/32 dev $bridge"
    # The attach physnet is mapped to the operator bridge so the preserved-entry
    # behaviour of the interconnect mapping is observable alongside the
    # interconnect physnet entry microovn adds below.
    lxc_exec "$chassis" "microovn.ovs-vsctl set Open_vSwitch . external-ids:ovn-bridge-mappings=$physnet:$bridge"
    lxc_exec "$chassis" "microovn.ovs-vsctl set bridge $bridge external-ids:microovn-bgp-peers=$tor_asn@$transit_peer"

    echo "# ($chassis) Creating the addressless anchor LRP (owner-set dynamic-routing-port-name)" >&3
    lxc_exec "$chassis" \
        "microovn.ovn-nbctl \
            lr-add $lr \
            -- set Logical_Router $lr options:chassis=$chassis \
            -- lrp-add $lr $lrp 02:00:00:00:00:02 \
            -- set Logical_Router_Port $lrp options:dynamic-routing-port-name=$bridge"

    echo "# ($chassis) Creating the fabric localnet switch ($physnet) for the fabric patch" >&3
    # The anchor LRP must be bound to the fabric switch (via a router LSP) so the
    # switch's datapath is chassis-bound and ovn-controller creates the fabric
    # localnet patch on br-bgp — a localnet-only switch never yields a patch.
    lxc_exec "$chassis" \
        "microovn.ovn-nbctl \
            ls-add $fabric_switch \
            -- lsp-add $fabric_switch $fabric_localnet \
            -- lsp-set-type $fabric_localnet localnet \
            -- lsp-set-options $fabric_localnet network_name=$physnet \
            -- lsp-set-addresses $fabric_localnet unknown \
            -- lsp-add $fabric_switch lsp-$lr-to-$fabric_switch \
            -- lsp-set-type lsp-$lr-to-$fabric_switch router \
            -- lsp-set-options lsp-$lr-to-$fabric_switch router-port=$lrp \
            -- lsp-set-addresses lsp-$lr-to-$fabric_switch router"

    echo "# ($chassis) Creating the Neutron interconnect topology ($provider_physnet)" >&3
    lxc_exec "$chassis" \
        "microovn.ovn-nbctl \
            ls-add $provider_switch \
            -- set Logical_Switch $provider_switch external_ids:microovn-bgp-provider=true \
            -- lsp-add $provider_switch $provider_localnet \
            -- lsp-set-type $provider_localnet localnet \
            -- lsp-set-options $provider_localnet network_name=$provider_physnet \
            -- lsp-set-addresses $provider_localnet unknown \
            -- ls-add $ic_switch \
            -- lsp-add $ic_switch $ic_localnet \
            -- lsp-set-type $ic_localnet localnet \
            -- lsp-set-options $ic_localnet network_name=$provider_physnet \
            -- lsp-set-addresses $ic_localnet unknown \
            -- lr-add bgp-lr-main \
            -- set Logical_Router bgp-lr-main options:chassis=$chassis \
            -- set Logical_Router bgp-lr-main options:dynamic-routing-redistribute=connected-as-host,nat \
            -- lrp-add bgp-lr-main $provider_lrp 02:00:00:00:00:03 \
            -- lsp-add $provider_switch $provider_lsp \
            -- lsp-set-type $provider_lsp router \
            -- lsp-set-options $provider_lsp router-port=$provider_lrp \
            -- lsp-set-addresses $provider_lsp router \
            -- lrp-add bgp-lr-main $ic_lrp $ic_mac \
            -- lsp-add $ic_switch bgp-lsp-$ic_switch-to-bgp-lr-main \
            -- lsp-set-type bgp-lsp-$ic_switch-to-bgp-lr-main router \
            -- lsp-set-options bgp-lsp-$ic_switch-to-bgp-lr-main router-port=$ic_lrp \
            -- lsp-set-addresses bgp-lsp-$ic_switch-to-bgp-lr-main router"

    # Floating-IP data path: the chassis router is linked to bgp-lr-main over a
    # peering switch (as Neutron does), bgp-lr-main DNATs the FIP to a backend
    # "VM" (a netns bound to an OVS port), the chassis router routes the FIP
    # towards bgp-lr-main, and bgp-lr-main sends everything else back to the
    # chassis router (whose default is learned from the ToR).
    echo "# ($chassis) Creating the FIP data path (peering link, FIP DNAT, backend VM)" >&3
    lxc_exec "$chassis" \
        "microovn.ovn-nbctl \
            ls-add ls-peer \
            -- lrp-add $lr peer-lrp-chassis 02:00:00:00:00:22 $peer_chassis_ip/24 \
            -- lrp-add bgp-lr-main peer-lrp-main 02:00:00:00:00:21 $peer_main_ip/24 \
            -- lsp-add ls-peer lsp-peer-chassis \
            -- lsp-set-type lsp-peer-chassis router \
            -- lsp-set-options lsp-peer-chassis router-port=peer-lrp-chassis \
            -- lsp-set-addresses lsp-peer-chassis router \
            -- lsp-add ls-peer lsp-peer-main \
            -- lsp-set-type lsp-peer-main router \
            -- lsp-set-options lsp-peer-main router-port=peer-lrp-main \
            -- lsp-set-addresses lsp-peer-main router \
            -- lrp-add bgp-lr-main backend-lrp 02:00:00:00:00:04 10.99.0.1/24 \
            -- ls-add ls-backend \
            -- lsp-add ls-backend lsp-vm1 \
            -- lsp-set-addresses lsp-vm1 '02:00:00:00:00:10 10.99.0.10' \
            -- lsp-add ls-backend lsp-backend-main \
            -- lsp-set-type lsp-backend-main router \
            -- lsp-set-options lsp-backend-main router-port=backend-lrp \
            -- lsp-set-addresses lsp-backend-main router \
            -- lr-nat-add bgp-lr-main dnat_and_snat $fip 10.99.0.10 \
            -- lr-route-add $lr $fip/32 $peer_main_ip \
            -- lr-route-add bgp-lr-main 0.0.0.0/0 $peer_chassis_ip"
    lxc_exec "$chassis" "ip netns add vm1 && \
        microovn.ovs-vsctl --may-exist add-port br-int vm1 -- set Interface vm1 type=internal && \
        ip link set vm1 netns vm1 && \
        microovn.ovs-vsctl set Interface vm1 external_ids:iface-id=lsp-vm1 && \
        ip netns exec vm1 ip link set vm1 address 02:00:00:00:00:10 && \
        ip netns exec vm1 ip addr add 10.99.0.10/24 dev vm1 && \
        ip netns exec vm1 ip link set vm1 up && \
        ip netns exec vm1 ip route add default via 10.99.0.1"
    # The FIP /32 producer (Neutron's / OVN's redistribute=nat in production)
    # and a destination behind the ToR for the egress check.
    lxc_exec "$chassis" "ip route add $fip/32 dev lo table 42 metric 50"
    lxc_exec "$BGP_PEER" "ip addr add $tor_behind/32 dev lo"

    echo "# ($chassis) Stamping chassis knobs" >&3
    lxc_exec "$chassis" "microovn.ovs-vsctl set Open_vSwitch . external-ids:microovn-bgp-asn=$host_asn"
    lxc_exec "$chassis" "microovn.ovs-vsctl set Open_vSwitch . external-ids:microovn-bgp-router-id=$router_id"

    echo "# ($chassis) Waiting for the reconciler to peer on the bridge (next 30s tick)" >&3
    wait_until "attach_bridge_onlink_route $chassis $bridge $transit_peer" false 60

    # MicroOVN owns the dynamic-routing plumbing (dynamic-routing + a default
    # vrf-id of 10), same as attach_bridge_peering.
    learn_table=$(attach_learn_table "$lr")
    assert_equal "10" "$learn_table"

    echo "# ($chassis) Waiting on established BGP with $BGP_PEER" >&3
    wait_until "attach_bgp_established $chassis" false 60

    echo "# ($chassis) Waiting on default route learned into the learn table $learn_table" >&3
    wait_until "attach_default_route $chassis $learn_table" false 60

    echo "# ($chassis) Waiting for the collapsed provider mapping + fabric mapping" >&3
    # Bridge-peering collapses the interconnect onto the operator bridge: no
    # NIC-less microovn-ic bridge is created, and the provider physnet is
    # registered against br-bgp (alongside the operator's fabric physnet).
    wait_until "interconnect_bridge_gone $chassis" false 10

    run lxc_exec "$chassis" "microovn.ovs-vsctl get Open_vSwitch . external-ids:ovn-bridge-mappings"
    assert_success
    assert_output --partial "$provider_physnet:$bridge"
    assert_output --partial "$physnet:$bridge"

    echo "# ($chassis) Waiting for the fabric localnet patch + steering flows on $bridge" >&3
    wait_until "bridge_steer_installed $chassis $bridge" false 60

    # The operator bridge carries the local-delivery exceptions (the bridge's own
    # IPv4 and the link-local IPv6 range) above the blanket steer, and the blanket
    # steer rewrites the FIP frame's destination to the fabric LRP MAC.
    run lxc_exec "$chassis" "microovn.ovs-ofctl dump-flows $bridge"
    assert_success
    assert_output --partial "priority=1000,ip,in_port="
    assert_output --partial "nw_dst=$transit_host"
    assert_output --partial "priority=1000,ipv6,in_port="
    assert_output --partial "ipv6_dst=fe80::/10"
    assert_output --partial "mod_dl_dst:02:00:00:00:00:02"

    # The fabric default BIRD learned (table 10) is imported by ovn-controller
    # as a Learned_Route on the chassis router's fabric LRP, which is what
    # lets northd route the FIP replies back out to the ToR.
    wait_until "bridge_default_learned $chassis" false 60

    # End-to-end FIP data path. The ToR learns the FIP /32 over BGP, then:
    #  - ingress: the ToR pings the FIP (steered into the fabric LRP, DNAT'd to
    #    the backend VM on bgp-lr-main);
    #  - egress: the backend VM pings a destination behind the ToR (the reply
    #    path / chassis router's learned default via the addressless LRP).
    echo "# ($BGP_PEER) Waiting to receive the FIP $fip/32 over BGP" >&3
    wait_until "container_has_ipv4_route $BGP_PEER $fip $BGP_CONTAINER_INT_IFACE" false 60
    echo "# ($BGP_PEER) Pinging the FIP $fip (ingress + reply)" >&3
    wait_until "tor_pings $BGP_PEER $fip" false 60
    echo "# ($chassis) Pinging $tor_behind from the backend VM (egress)" >&3
    wait_until "vm_pings $chassis $tor_behind" false 60

    echo "# ($chassis) Removing the bridge peers intent to detach" >&3
    lxc_exec "$chassis" "microovn.ovs-vsctl remove bridge $bridge external-ids microovn-bgp-peers"

    echo "# ($chassis) Waiting for the reconciler to detach (next 30s tick)" >&3
    wait_until "attach_bridge_onlink_route_gone $chassis $bridge" false 60
    wait_until "attach_bird_config_gone $chassis" false 30

    # The steering flows are removed on bridge detach.
    wait_until "bridge_steer_gone $chassis $bridge" false 60

    # With no intents left, the provider mapping entry is removed (the fabric
    # entry the operator owns stays); no interconnect bridge is created to tear
    # down in the bridge-peering path.
    wait_until "interconnect_bridge_gone $chassis" false 10
    run lxc_exec "$chassis" "microovn.ovs-vsctl get Open_vSwitch . external-ids:ovn-bridge-mappings"
    refute_output --partial "$provider_physnet:$bridge"

    # The operator's bridge IPv4 survives detach.
    attach_bridge_ipv4_present "$chassis" "$bridge" "$transit_host/32"

    # Leave the topology clean for the next test.
    lxc_exec "$chassis" "microovn.ovn-nbctl lr-del bgp-lr-main || true; \
        microovn.ovn-nbctl ls-del $ic_switch || true; \
        microovn.ovn-nbctl ls-del $provider_switch || true; \
        microovn.ovn-nbctl ls-del $fabric_switch || true; \
        microovn.ovn-nbctl ls-del ls-peer || true; \
        microovn.ovn-nbctl ls-del ls-backend || true; \
        microovn.ovn-nbctl lr-del $lr || true" || true
    lxc_exec "$chassis" "ip netns del vm1; microovn.ovs-vsctl --if-exists del-port br-int vm1; ip route flush table 42" || true
    lxc_exec "$BGP_PEER" "ip addr del $tor_behind/32 dev lo" || true
    lxc_exec "$chassis" "microovn.ovs-vsctl del-br $bridge" || true
}

# attach_interconnect
#
# Simulates the Neutron Core OVN BGP interconnect topology (flat provider
# network, interconnect switch, bgp-lr-main) alongside the standard attach
# fixture, on a provider physnet distinct from the attach uplink. Verifies
# MicroOVN creates the NIC-less microovn-ic bridge, registers it in
# ovn-bridge-mappings under the provider physnet, installs the two cookie-scoped
# forwarding flows once both localnet patch ports are ready, and tears it all
# down on marker removal.
attach_interconnect() {
    local chassis="$TEST_CONTAINER"
    local tor_asn=4200000100
    local host_asn=4210000001
    local router_id=192.0.2.1
    local physnet=extnet
    local provider_physnet=provnet1
    local bridge=br-bgp
    local lr=lr-ext
    local ls=ls-ext
    local lrp=lrp-ext
    # Deliberately NOT Neutron-named: the resolver discovers by marker + graph.
    local provider_switch=flat-provider-sw
    local provider_localnet=flat-provider-localnet
    local ic_switch=interconnect-sw
    local ic_localnet=interconnect-sw-localnet
    local ic_lrp=bgp-lr-main-ic-lrp
    local ic_mac=02:00:00:00:00:01
    local provider_lrp=bgp-lr-main-provider-lrp
    local provider_lsp=bgp-lsp-flat-provider-sw-to-bgp-lr-main

    # Start the FRR peer on the ToR interface (unnumbered).
    echo "# Starting BGP on $BGP_PEER" >&3
    lxc_exec "$BGP_PEER" "ip link set $BGP_CONTAINER_INT_IFACE up"
    wait_until "attach_peer_link_local_is_set $BGP_PEER $BGP_CONTAINER_INT_IFACE" false 30
    frr_start_bgp_unnumbered "$BGP_PEER" "$tor_asn" "$BGP_CONTAINER_INT_IFACE"
    local peer_ll
    peer_ll=$(attach_peer_link_local "$BGP_PEER" "$BGP_CONTAINER_INT_IFACE")

    echo "# ($chassis) Creating owner peer bridge + attach topology" >&3
    lxc_exec "$chassis" "microovn.ovs-vsctl add-br $bridge"
    lxc_exec "$chassis" "microovn.ovs-vsctl add-port $bridge $OVN_CONTAINER_INT_IFACE"
    lxc_exec "$chassis" "microovn.ovs-vsctl set Open_vSwitch . external-ids:ovn-bridge-mappings=$physnet:$bridge"

    lxc_exec "$chassis" \
        "microovn.ovn-nbctl \
            lr-add $lr \
            -- set Logical_Router $lr options:chassis=$chassis \
            -- lrp-add $lr $lrp 02:00:00:00:00:02 \
            -- ls-add $ls \
            -- lsp-add $ls lsp-$lr \
            -- lsp-set-type lsp-$lr router \
            -- lsp-set-options lsp-$lr router-port=$lrp \
            -- lsp-set-addresses lsp-$lr router \
            -- lsp-add $ls lsp-$ls-localnet \
            -- lsp-set-type lsp-$ls-localnet localnet \
            -- lsp-set-options lsp-$ls-localnet network_name=$physnet localnet_learn_fdb=true \
            -- lsp-set-addresses lsp-$ls-localnet unknown"

    echo "# ($chassis) Creating the Neutron interconnect topology ($provider_physnet)" >&3
    lxc_exec "$chassis" \
        "microovn.ovn-nbctl \
            ls-add $provider_switch \
            -- set Logical_Switch $provider_switch external_ids:microovn-bgp-provider=true \
            -- lsp-add $provider_switch $provider_localnet \
            -- lsp-set-type $provider_localnet localnet \
            -- lsp-set-options $provider_localnet network_name=$provider_physnet \
            -- lsp-set-addresses $provider_localnet unknown \
            -- ls-add $ic_switch \
            -- lsp-add $ic_switch $ic_localnet \
            -- lsp-set-type $ic_localnet localnet \
            -- lsp-set-options $ic_localnet network_name=$provider_physnet \
            -- lsp-set-addresses $ic_localnet unknown \
            -- lr-add bgp-lr-main \
            -- set Logical_Router bgp-lr-main options:chassis=$chassis \
            -- lrp-add bgp-lr-main $provider_lrp 02:00:00:00:00:03 \
            -- lsp-add $provider_switch $provider_lsp \
            -- lsp-set-type $provider_lsp router \
            -- lsp-set-options $provider_lsp router-port=$provider_lrp \
            -- lsp-set-addresses $provider_lsp router \
            -- lrp-add bgp-lr-main $ic_lrp $ic_mac \
            -- lsp-add $ic_switch bgp-lsp-$ic_switch-to-bgp-lr-main \
            -- lsp-set-type bgp-lsp-$ic_switch-to-bgp-lr-main router \
            -- lsp-set-options bgp-lsp-$ic_switch-to-bgp-lr-main router-port=$ic_lrp \
            -- lsp-set-addresses bgp-lsp-$ic_switch-to-bgp-lr-main router"

    echo "# ($chassis) Stamping attach markers and peers" >&3
    lxc_exec "$chassis" "microovn.ovs-vsctl set Open_vSwitch . external-ids:microovn-bgp-asn=$host_asn"
    lxc_exec "$chassis" "microovn.ovs-vsctl set Open_vSwitch . external-ids:microovn-bgp-router-id=$router_id"
    lxc_exec "$chassis" "microovn.ovn-nbctl set Logical_Router_Port $lrp external_ids:microovn-bgp-attach=true"
    lxc_exec "$chassis" "microovn.ovn-nbctl set Logical_Router_Port $lrp external_ids:microovn-bgp-peers=$tor_asn@$peer_ll"

    echo "# ($chassis) Waiting for the interconnect bridge" >&3
    wait_until "interconnect_bridge_exists $chassis" false 60

    # The mapping must carry the provider physnet -> interconnect bridge entry
    # (the owner's unrelated entries are preserved).
    run lxc_exec "$chassis" "microovn.ovs-vsctl get Open_vSwitch . external-ids:ovn-bridge-mappings"
    assert_success
    assert_output --partial "$provider_physnet:microovn-ic"
    assert_output --partial "$physnet:$bridge"

    echo "# ($chassis) Waiting for the two interconnect flows" >&3
    wait_until "interconnect_flows_installed $chassis" false 60

    # provider->interconnect rewrites dst to bgp-lr-main's interconnect MAC.
    run lxc_exec "$chassis" "microovn.ovs-ofctl dump-flows microovn-ic"
    assert_success
    assert_output --partial "mod_dl_dst:$ic_mac"

    echo "# ($chassis) Removing the attach marker to detach (interconnect torn down)" >&3
    lxc_exec "$chassis" "microovn.ovn-nbctl remove Logical_Router_Port $lrp external_ids microovn-bgp-attach"
    wait_until "interconnect_bridge_gone $chassis" false 60

    # Leave the topology clean for the next test.
    lxc_exec "$chassis" "microovn.ovn-nbctl ls-del $ls || true; microovn.ovn-nbctl lr-del $lr || true; \
        microovn.ovn-nbctl lr-del bgp-lr-main || true; \
        microovn.ovn-nbctl ls-del $ic_switch || true; \
        microovn.ovn-nbctl ls-del $provider_switch || true" || true
    lxc_exec "$chassis" "microovn.ovs-vsctl del-br $bridge" || true
}

# attach_discover_bgp_established CONTAINER — the bridge discover BGP protocol
# (and its dynamically-spawned ToR session, named bridge_*_discover_*) has at
# least one Established session.
attach_discover_bgp_established() {
    local container=$1; shift
    lxc_exec "$container" \
        "microovn.birdc show protocols | grep -qE 'bridge_[0-9]+_discover.*Established'"
}

# frr_nexthop_is PEER PREFIX NEXTHOP — the FRR peer has a BGP route to PREFIX
# whose next hop is NEXTHOP.
frr_nexthop_is() {
    local peer=$1; shift
    local prefix=$1; shift
    local nexthop=$1; shift
    lxc_exec "$peer" "vtysh -c 'show bgp ipv4 unicast $prefix' | grep -F \"$nexthop\""
}

# attach_bridge_peering_discover
#
# The unnumbered bridge-peering datapath now runs through the redirect internals:
# the bridge carries microovn-bgp-peers=discover (no declared peer, no bridge
# IPv4), microovn redirects the addressless anchor LRP's BGP to a single OVS
# internal port (no veth, no VRF) and BIRD sources the LRP's link-local,
# advertising that link-local as the IPv4 next hop (RFC 8950 extended next hop).
# Asserts Established + the FRR
# peer receives the advertised route with the LRP's link-local as next hop, then
# a clean detach on external-id removal.
attach_bridge_peering_discover() {
    local chassis="$TEST_CONTAINER"
    local tor_asn=4200000100
    local host_asn=4210000001
    local router_id=192.0.2.1
    local physnet=extnet
    local bridge=br-bgp
    local lr=lr-ext
    local ls=ls-ext
    local lrp=lrp-ext

    # Defensive: clear any leftover owner topology from a prior fixture so the
    # externally-owned bridge/LR created below don't collide.
    lxc_exec "$chassis" "microovn.ovs-vsctl --if-exists del-br $bridge" || true
    lxc_exec "$chassis" "microovn.ovn-nbctl --if-exists lr-del $lr" || true

    lxc_exec "$BGP_PEER" "ip link set $BGP_CONTAINER_INT_IFACE up"
    wait_until "attach_peer_link_local_is_set $BGP_PEER $BGP_CONTAINER_INT_IFACE" false 30
    frr_start_bgp_unnumbered "$BGP_PEER" "$tor_asn" "$BGP_CONTAINER_INT_IFACE"

    echo "# ($chassis) Creating the operator bridge, provider topology and anchor LRP" >&3
    lxc_exec "$chassis" "microovn.ovs-vsctl add-br $bridge"
    lxc_exec "$chassis" "microovn.ovs-vsctl add-port $bridge $OVN_CONTAINER_INT_IFACE"
    lxc_exec "$chassis" "microovn.ovs-vsctl set Open_vSwitch . external-ids:ovn-bridge-mappings=$physnet:$bridge"
    lxc_exec "$chassis" "ip link set $bridge up"
    lxc_exec "$chassis" "microovn.ovs-vsctl set bridge $bridge external-ids:microovn-bgp-peers=discover"

    # The addressless anchor LRP is wired to a provider switch via a localnet
    # (with localnet_learn_fdb so OVN learns the ToR MAC and return traffic
    # egresses), mirroring the attach fixture, and carries the owner-set
    # dynamic-routing-port-name back-compat anchor.
    lxc_exec "$chassis" \
        "microovn.ovn-nbctl \
            lr-add $lr \
            -- set Logical_Router $lr options:chassis=$chassis \
            -- lrp-add $lr $lrp 02:00:00:00:00:02 \
            -- set Logical_Router_Port $lrp options:dynamic-routing-port-name=$bridge \
            -- ls-add $ls \
            -- lsp-add $ls lsp-$lr \
            -- lsp-set-type lsp-$lr router \
            -- lsp-set-options lsp-$lr router-port=$lrp \
            -- lsp-set-addresses lsp-$lr router \
            -- lsp-add $ls lsp-$ls-localnet \
            -- lsp-set-type lsp-$ls-localnet localnet \
            -- lsp-set-options lsp-$ls-localnet network_name=$physnet localnet_learn_fdb=true \
            -- lsp-set-addresses lsp-$ls-localnet unknown"

    lxc_exec "$chassis" "microovn.ovs-vsctl set Open_vSwitch . external-ids:microovn-bgp-asn=$host_asn"
    lxc_exec "$chassis" "microovn.ovs-vsctl set Open_vSwitch . external-ids:microovn-bgp-router-id=$router_id"

    echo "# ($chassis) Waiting for the redirect to attach (next 30s tick)" >&3
    wait_until "attach_redirect_set $chassis $lrp" false 60

    echo "# ($chassis) Waiting for the discover session to establish" >&3
    wait_until "attach_discover_bgp_established $chassis" false 60

    # The redirect pinpoints BIRD to the anchor LRP's link-local and advertises
    # that link-local as the IPv4 next hop.
    run lxc_exec "$chassis" \
        "grep -q 'next hop self ebgp' /var/snap/microovn/common/data/bird/bird.conf && grep -q 'extended next hop on' /var/snap/microovn/common/data/bird/bird.conf && grep -q 'interface \"mp' /var/snap/microovn/common/data/bird/bird.conf && grep -q 'neighbor range fe80::/10 external' /var/snap/microovn/common/data/bird/bird.conf"
    assert_success

    # Prove the export path: drop a chassis-local /32 and assert the FRR peer
    # receives it with the LRP's link-local (the internal port shares the LRP's
    # MAC, so its link-local is the LRP's) as the next hop.
    local advertised_ip=172.16.99.99
    local lrp_ll
    port=$(attach_host_port "$lrp")
    wait_until "attach_peer_link_local_is_set $chassis $port" false 30
    lrp_ll=$(attach_peer_link_local "$chassis" "$port")
    echo "# ($chassis) redirect port $port link-local is $lrp_ll" >&3
    lxc_exec "$chassis" "ip route add $advertised_ip/32 dev lo table 42 metric 50"
    echo "# ($BGP_PEER) Waiting to receive $advertised_ip/32 over BGP" >&3
    wait_until "container_has_ipv4_route $BGP_PEER $advertised_ip $BGP_CONTAINER_INT_IFACE" false 60
    wait_until "frr_nexthop_is $BGP_PEER $advertised_ip $lrp_ll" false 60
    lxc_exec "$chassis" "ip route del $advertised_ip/32 table 42"

    echo "# ($chassis) Removing the discover intent to detach" >&3
    lxc_exec "$chassis" "microovn.ovs-vsctl remove bridge $bridge external-ids microovn-bgp-peers"
    wait_until "attach_bird_config_gone $chassis" false 30
    wait_until "attach_redirect_gone $chassis $lrp" false 60
}

# attach_bridge_peering_per_vlan
#
# Two NUMBERED provider VLANs on one operator bridge (VLAN 100 and VLAN 200).
# Unnumbered bridge-peering moved to the redirect internals and can no longer mix
# with numbered peers on the same anchor, so both VLANs here are numbered /32
# point-to-point. Asserts two numbered BIRD BGP instances (uplink_0_peer_0 +
# uplink_1_peer_0), each bound to its <bridge>.<vlan> interface, both
# Established.
attach_bridge_peering_per_vlan() {
    local chassis="$TEST_CONTAINER"
    local tor_asn=4200000100
    local host_asn=4210000001
    local router_id=192.0.2.1
    local bridge=br-bgp
    local lr=lr-ext
    local lrp=lrp-ext
    local transit_host_100=10.0.2.1
    local transit_peer_100=10.0.2.2
    local transit_host_200=10.0.1.1
    local transit_peer_200=10.0.1.2
    local tor_ns=tor
    local tor_trunk=tor-trunk
    local tor_peer=tor-peer

    # Defensive: clear any leftover owner topology or emulated ToR from a prior
    # fixture so the externally-owned bridge/LR and the netns/veth created below
    # don't collide.
    lxc_exec "$chassis" "microovn.ovs-vsctl --if-exists del-br $bridge" || true
    lxc_exec "$chassis" "microovn.ovn-nbctl --if-exists lr-del $lr" || true
    lxc_exec "$chassis" "ip netns del $tor_ns 2>/dev/null; ip link del $tor_trunk 2>/dev/null; true" || true

    echo "# ($chassis) Creating the operator bridge with two provider VLAN intents" >&3
    lxc_exec "$chassis" "microovn.ovs-vsctl add-br $bridge"
    lxc_exec "$chassis" "microovn.ovs-vsctl add-port $bridge $OVN_CONTAINER_INT_IFACE"
    lxc_exec "$chassis" "ip link set $bridge up"
    lxc_exec "$chassis" "microovn.ovs-vsctl set bridge $bridge external-ids:microovn-bgp-peers.100=$tor_asn@$transit_peer_100"
    lxc_exec "$chassis" "microovn.ovs-vsctl set bridge $bridge external-ids:microovn-bgp-peers.200=$tor_asn@$transit_peer_200"
    # The provider VLAN subinterfaces are OVS *internal* ports with a tag (the
    # OVS-native way to expose a per-VLAN access interface); a Linux vlan device
    # on top of an OVS bridge is not switched through by OVS.
    lxc_exec "$chassis" "microovn.ovs-vsctl add-port $bridge $bridge.100 tag=100 -- set interface $bridge.100 type=internal && ip link set $bridge.100 up && ip addr add $transit_host_100/32 dev $bridge.100" || true
    lxc_exec "$chassis" "microovn.ovs-vsctl add-port $bridge $bridge.200 tag=200 -- set interface $bridge.200 type=internal && ip link set $bridge.200 up && ip addr add $transit_host_200/32 dev $bridge.200" || true

    # The ToR is emulated INSIDE the chassis with a network namespace + veth pair,
    # so no VLAN-tagged frame crosses the host LXD bridge (whose vlan_filtering
    # silently drops them). One veth end becomes a trunk port (trunks=100,200)
    # on br-bgp, so the tagged provider traffic is switched to the per-VLAN
    # internal ports entirely inside the container; the other end is homed in
    # $tor_ns and carries the provider VLANs as Linux VLAN subinterfaces, each
    # with the on-link route to its transit host so the ToR kernel answers the
    # chassis's ARP for each numbered peer.
    lxc_exec "$chassis" "ip netns add $tor_ns"
    lxc_exec "$chassis" "ip link add $tor_trunk type veth peer name $tor_peer"
    lxc_exec "$chassis" "microovn.ovs-vsctl add-port $bridge $tor_trunk"
    lxc_exec "$chassis" "microovn.ovs-vsctl set port $tor_trunk trunks=100,200"
    lxc_exec "$chassis" "ip link set $tor_trunk up"
    lxc_exec "$chassis" "ip link set $tor_peer netns $tor_ns"
    lxc_exec "$chassis" "ip netns exec $tor_ns ip link set lo up && \
        ip netns exec $tor_ns ip link set $tor_peer up && \
        ip netns exec $tor_ns ip link add link $tor_peer name $tor_peer.100 type vlan id 100 && \
        ip netns exec $tor_ns ip link add link $tor_peer name $tor_peer.200 type vlan id 200 && \
        ip netns exec $tor_ns ip link set $tor_peer.100 up && \
        ip netns exec $tor_ns ip link set $tor_peer.200 up && \
        ip netns exec $tor_ns ip addr add $transit_peer_100/32 dev $tor_peer.100 && \
        ip netns exec $tor_ns ip route add $transit_host_100/32 dev $tor_peer.100 && \
        ip netns exec $tor_ns ip addr add $transit_peer_200/32 dev $tor_peer.200 && \
        ip netns exec $tor_ns ip route add $transit_host_200/32 dev $tor_peer.200"

    # A second, standalone BIRD instance (from the microovn snap) plays the ToR
    # inside the netns, running one numbered eBGP session per provider VLAN.
    cat <<EOF | lxc_exec "$chassis" "cat > /tmp/tor-bird.conf"
log stderr all;
router id 192.0.2.2;

protocol device {
    scan time 5;
}

protocol direct {
    ipv4;
    ipv6;
}

protocol bgp tor_numbered_100 {
    local as $tor_asn;
    local $transit_peer_100;
    neighbor $transit_host_100 as $host_asn;
    interface "$tor_peer.100";
    onlink yes;
    ipv4 {
        next hop self;
        import all;
        export none;
    };
}

protocol bgp tor_numbered_200 {
    local as $tor_asn;
    local $transit_peer_200;
    neighbor $transit_host_200 as $host_asn;
    interface "$tor_peer.200";
    onlink yes;
    ipv4 {
        next hop self;
        import all;
        export none;
    };
}
EOF
    lxc_exec "$chassis" "ip netns exec $tor_ns /snap/microovn/current/usr/sbin/bird -c /tmp/tor-bird.conf -s /tmp/tor-bird.ctl -P /tmp/tor-bird.pid -f > /tmp/tor-bird.log 2>&1 & echo \$! > /tmp/tor-bird.shellpid"

    echo "# ($chassis) Creating the anchor LRP for $bridge" >&3
    lxc_exec "$chassis" \
        "microovn.ovn-nbctl \
            lr-add $lr \
            -- set Logical_Router $lr options:chassis=$chassis \
            -- lrp-add $lr $lrp 02:00:00:00:00:02 \
            -- set Logical_Router_Port $lrp options:dynamic-routing-port-name=$bridge"

    lxc_exec "$chassis" "microovn.ovs-vsctl set Open_vSwitch . external-ids:microovn-bgp-asn=$host_asn"
    lxc_exec "$chassis" "microovn.ovs-vsctl set Open_vSwitch . external-ids:microovn-bgp-router-id=$router_id"

    echo "# ($chassis) Waiting for both BGP instances to establish" >&3
    wait_until "attach_protocol_established $chassis uplink_0_peer_0" false 60
    wait_until "attach_protocol_established $chassis uplink_1_peer_0" false 60

    # Two numbered BIRD BGP instances, one per VLAN, bound to their VLAN
    # subinterface /32 point-to-point.
    run lxc_exec "$chassis" "grep -c 'protocol bgp ' /var/snap/microovn/common/data/bird/bird.conf"
    assert_output --regexp '^2$'
    run lxc_exec "$chassis" \
        "grep -q 'interface \"$bridge.100\";' /var/snap/microovn/common/data/bird/bird.conf && grep -q 'interface \"$bridge.200\";' /var/snap/microovn/common/data/bird/bird.conf && grep -q 'neighbor $transit_peer_100 as $tor_asn;' /var/snap/microovn/common/data/bird/bird.conf && grep -q 'neighbor $transit_peer_200 as $tor_asn;' /var/snap/microovn/common/data/bird/bird.conf"
    assert_success

    echo "# ($chassis) Removing the per-VLAN intents to detach" >&3
    lxc_exec "$chassis" "microovn.ovs-vsctl remove bridge $bridge external-ids microovn-bgp-peers.100 microovn-bgp-peers.200"
    wait_until "attach_bird_config_gone $chassis" false 30

    # Tear down the emulated ToR so no netns/veth survives into the next fixture.
    lxc_exec "$chassis" "kill \$(cat /tmp/tor-bird.shellpid) 2>/dev/null; ip netns del $tor_ns 2>/dev/null; microovn.ovs-vsctl --if-exists del-port $bridge $tor_trunk 2>/dev/null; ip link del $tor_trunk 2>/dev/null; true" || true
}

# attach_external_router_multiprovider
#
# Same shape as attach_external_router, but two providers: each its own OVN
# logical router (pinned to the chassis) carrying a distinct owner-set
# dynamic-routing-vrf-id (100 / 200) and its own per-LRP advertise-table
# (142 / 242), attached over two separate provider links (eth1 / eth2) to the
# same FRR ToR (one AS, two unnumbered eBGP sessions). Verifies the
# multi-provider attach path end-to-end: microovn provisions per-router VRFs,
# renders one BIRD config with per-provider routing tables (attach_N) and
# per-provider vrfs (ovnvrf100/ovnvrf200), forms two Established sessions and
# learns the default into each provider's own VRF table (no cross-leak).
attach_external_router_multiprovider() {
    local chassis="$TEST_CONTAINER"
    local tor_asn=4200000100
    local host_asn=4210000001
    local router_id=192.0.2.1

    local physnet_a=extnet-a
    local bridge_a=br-prov-a
    local lr_a=lr-a
    local ls_a=ls-a
    local lrp_a=lrp-a
    local learn_a=100
    local advert_a=142

    local physnet_b=extnet-b
    local bridge_b=br-prov-b
    local lr_b=lr-b
    local ls_b=ls-b
    local lrp_b=lrp-b
    local learn_b=200
    local advert_b=242

    # Start the FRR ToR on both provider links (one AS, two unnumbered sessions).
    echo "# Starting BGP on $BGP_PEER ($BGP_CONTAINER_INT_IFACE + $BGP_FABRIC_INT_IFACE)" >&3
    lxc_exec "$BGP_PEER" "ip link set $BGP_CONTAINER_INT_IFACE up"
    lxc_exec "$BGP_PEER" "ip link set $BGP_FABRIC_INT_IFACE up"
    wait_until "attach_peer_link_local_is_set $BGP_PEER $BGP_CONTAINER_INT_IFACE" false 30
    wait_until "attach_peer_link_local_is_set $BGP_PEER $BGP_FABRIC_INT_IFACE" false 30
    frr_start_bgp_unnumbered "$BGP_PEER" "$tor_asn" "$BGP_CONTAINER_INT_IFACE" "$BGP_FABRIC_INT_IFACE"

    local peer_ll_a peer_ll_b
    peer_ll_a=$(attach_peer_link_local "$BGP_PEER" "$BGP_CONTAINER_INT_IFACE")
    peer_ll_b=$(attach_peer_link_local "$BGP_PEER" "$BGP_FABRIC_INT_IFACE")
    echo "# ($BGP_PEER) link-locals: $peer_ll_a (eth1), $peer_ll_b (eth2)" >&3

    echo "# ($chassis) Creating the two provider bridges and their bridge mappings" >&3
    lxc_exec "$chassis" "microovn.ovs-vsctl add-br $bridge_a"
    lxc_exec "$chassis" "microovn.ovs-vsctl add-port $bridge_a $OVN_CONTAINER_INT_IFACE"
    lxc_exec "$chassis" "microovn.ovs-vsctl add-br $bridge_b"
    lxc_exec "$chassis" "microovn.ovs-vsctl add-port $bridge_b $OVN_FABRIC_INT_IFACE"
    lxc_exec "$chassis" "microovn.ovs-vsctl set Open_vSwitch . external-ids:ovn-bridge-mappings=$physnet_a:$bridge_a,$physnet_b:$bridge_b"

    echo "# ($chassis) Creating provider A topology (vrf-id $learn_a)" >&3
    lxc_exec "$chassis" \
        "microovn.ovn-nbctl \
            lr-add $lr_a \
            -- set Logical_Router $lr_a options:chassis=$chassis options:dynamic-routing-vrf-id=$learn_a \
            -- lrp-add $lr_a $lrp_a 02:00:00:00:00:02 \
            -- ls-add $ls_a \
            -- lsp-add $ls_a lsp-$lr_a \
            -- lsp-set-type lsp-$lr_a router \
            -- lsp-set-options lsp-$lr_a router-port=$lrp_a \
            -- lsp-set-addresses lsp-$lr_a router \
            -- lsp-add $ls_a lsp-$ls_a-localnet \
            -- lsp-set-type lsp-$ls_a-localnet localnet \
            -- lsp-set-options lsp-$ls_a-localnet network_name=$physnet_a localnet_learn_fdb=true \
            -- lsp-set-addresses lsp-$ls_a-localnet unknown"

    echo "# ($chassis) Creating provider B topology (vrf-id $learn_b)" >&3
    lxc_exec "$chassis" \
        "microovn.ovn-nbctl \
            lr-add $lr_b \
            -- set Logical_Router $lr_b options:chassis=$chassis options:dynamic-routing-vrf-id=$learn_b \
            -- lrp-add $lr_b $lrp_b 02:00:00:00:00:03 \
            -- ls-add $ls_b \
            -- lsp-add $ls_b lsp-$lr_b \
            -- lsp-set-type lsp-$lr_b router \
            -- lsp-set-options lsp-$lr_b router-port=$lrp_b \
            -- lsp-set-addresses lsp-$lr_b router \
            -- lsp-add $ls_b lsp-$ls_b-localnet \
            -- lsp-set-type lsp-$ls_b-localnet localnet \
            -- lsp-set-options lsp-$ls_b-localnet network_name=$physnet_b localnet_learn_fdb=true \
            -- lsp-set-addresses lsp-$ls_b-localnet unknown"

    echo "# ($chassis) Stamping attach markers with per-provider advertise tables" >&3
    lxc_exec "$chassis" "microovn.ovs-vsctl set Open_vSwitch . external-ids:microovn-bgp-asn=$host_asn"
    lxc_exec "$chassis" "microovn.ovs-vsctl set Open_vSwitch . external-ids:microovn-bgp-router-id=$router_id"
    lxc_exec "$chassis" "microovn.ovn-nbctl set Logical_Router_Port $lrp_a external_ids:microovn-bgp-attach=true external_ids:microovn-bgp-peers=$tor_asn@$peer_ll_a external_ids:microovn-bgp-advertise-table=$advert_a"
    lxc_exec "$chassis" "microovn.ovn-nbctl set Logical_Router_Port $lrp_b external_ids:microovn-bgp-attach=true external_ids:microovn-bgp-peers=$tor_asn@$peer_ll_b external_ids:microovn-bgp-advertise-table=$advert_b"

    echo "# ($chassis) Waiting for both redirects to be provisioned" >&3
    wait_until "attach_redirect_set $chassis $lrp_a" false 60
    wait_until "attach_redirect_set $chassis $lrp_b" false 60

    # Each provider keeps its own owner-set VRF table.
    run lxc_exec "$chassis" "microovn.ovn-nbctl get Logical_Router $lr_a options:dynamic-routing-vrf-id"
    assert_output --partial "$learn_a"
    run lxc_exec "$chassis" "microovn.ovn-nbctl get Logical_Router $lr_b options:dynamic-routing-vrf-id"
    assert_output --partial "$learn_b"

    # The rendered BIRD config is the per-provider multi-provider unnumbered
    # form: distinct BIRD routing tables and advertise tables per provider, no
    # VRF directive (option-2 internal ports), unnumbered link-local source.
    run lxc_exec "$chassis" \
        "grep -q 'ipv4 table attach_0;' /var/snap/microovn/common/data/bird/bird.conf && \
         grep -q 'ipv4 table attach_1;' /var/snap/microovn/common/data/bird/bird.conf && \
         grep -q 'interface \"mp' /var/snap/microovn/common/data/bird/bird.conf && \
         grep -q 'next hop self ebgp;' /var/snap/microovn/common/data/bird/bird.conf && \
         grep -q 'kernel table $advert_a' /var/snap/microovn/common/data/bird/bird.conf && \
         grep -q 'kernel table $advert_b' /var/snap/microovn/common/data/bird/bird.conf"
    assert_success
    run lxc_exec "$chassis" "grep -q 'vrf ' /var/snap/microovn/common/data/bird/bird.conf"
    assert_failure

    echo "# ($chassis) Waiting on both BGP sessions" >&3
    wait_until "attach_bgp_established $chassis" false 60
    wait_until "attach_protocol_established $chassis uplink_1_peer_0" false 60

    echo "# ($chassis) Waiting on defaults learned into each provider VRF" >&3
    wait_until "attach_default_route $chassis $learn_a" false 60
    wait_until "attach_default_route $chassis $learn_b" false 60

    echo "# ($chassis) Detaching both providers" >&3
    lxc_exec "$chassis" "microovn.ovn-nbctl remove Logical_Router_Port $lrp_a external_ids microovn-bgp-attach"
    lxc_exec "$chassis" "microovn.ovn-nbctl remove Logical_Router_Port $lrp_b external_ids microovn-bgp-attach"
    wait_until "attach_redirect_gone $chassis $lrp_a" false 60
    wait_until "attach_redirect_gone $chassis $lrp_b" false 60
    wait_until "attach_bird_config_gone $chassis" false 30

    # Tear down the externally-owned topology this fixture created.
    lxc_exec "$chassis" "microovn.ovs-vsctl --if-exists del-br $bridge_a" || true
    lxc_exec "$chassis" "microovn.ovs-vsctl --if-exists del-br $bridge_b" || true
    lxc_exec "$chassis" "microovn.ovn-nbctl --if-exists ls-del $ls_a" || true
    lxc_exec "$chassis" "microovn.ovn-nbctl --if-exists ls-del $ls_b" || true
    lxc_exec "$chassis" "microovn.ovn-nbctl --if-exists lr-del $lr_a" || true
    lxc_exec "$chassis" "microovn.ovn-nbctl --if-exists lr-del $lr_b" || true

    # The shared teardown only resets eth1 on the peer; leave eth2 clean too.
    lxc_exec "$BGP_PEER" "ip addr flush dev $BGP_FABRIC_INT_IFACE" || true
    lxc_exec "$BGP_PEER" "ip link set $BGP_FABRIC_INT_IFACE down" || true
    lxc_exec "$BGP_PEER" "ip link set $BGP_FABRIC_INT_IFACE up" || true
}

bgp_attach_register_test_functions
