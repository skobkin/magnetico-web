package mainline

import (
	"net"
	"testing"

	"github.com/skobkin/magnetico-web/internal/netpolicy"
)

func TestRoutingTableSizeAndClearingCounter(t *testing.T) {
	policy := netpolicy.New(netpolicy.Options{AllowNonGlobal: true})
	rt := newRoutingTable(2, policy) // at most 2×2 nodes before a clearing
	before := Counters().RTClearings
	rt.addNodes([]net.UDPAddr{{IP: net.IPv4(1, 1, 1, 1), Port: 6881}, {IP: net.IPv4(1, 1, 1, 2), Port: 6881}})
	if rt.size() != 2 {
		t.Fatalf("size %d", rt.size())
	}
	is := &IndexingService{nodes: rt}
	if is.RoutingTableNodes() != 2 {
		t.Fatal("RoutingTableNodes")
	}
	rt.addNodes([]net.UDPAddr{{IP: net.IPv4(1, 1, 1, 3), Port: 6881}, {IP: net.IPv4(1, 1, 1, 4), Port: 6881}, {IP: net.IPv4(1, 1, 1, 5), Port: 6881}})
	if got := Counters().RTClearings - before; got != 1 {
		t.Fatalf("clearings %d, want 1", got)
	}
	if rt.size() != 3 {
		t.Fatalf("size after clearing %d", rt.size())
	}
}
