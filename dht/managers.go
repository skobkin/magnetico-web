package dht

import (
	"net"
	"sync"

	"github.com/skobkin/magnetico-web/dht/mainline"
	"github.com/skobkin/magnetico-web/internal/netpolicy"
)

type Service interface {
	Start()
	Terminate()
}

type Result interface {
	InfoHash() [20]byte
	PeerAddrs() []net.TCPAddr
}

type Manager struct {
	mu               sync.RWMutex
	output           chan Result
	indexingServices []Service
}

// NewManager starts one indexing service per address. They share policy, the
// egress policy (nil means netpolicy.Default()). warnf receives operational
// warnings (nil means log.Printf).
func NewManager(addrs []string, maxNeighbors uint, bootstrappingNodes []string, policy *netpolicy.Policy,
	warnf func(format string, args ...any),
) *Manager {
	if policy == nil {
		policy = netpolicy.Default()
	}
	manager := new(Manager)
	manager.output = make(chan Result, 20)

	for _, addr := range addrs {
		service := mainline.NewIndexingService(addr, maxNeighbors, mainline.IndexingServiceEventHandlers{
			OnResult: manager.onIndexingResult,
			Warnf:    warnf,
		}, bootstrappingNodes, policy)
		manager.indexingServices = append(manager.indexingServices, service)
		service.Start()
	}

	return manager
}

func (m *Manager) Output() <-chan Result {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.output
}

// onIndexingResult delivers a result without blocking. When the channel is
// full it is replaced, under the write lock, by a larger one: pending results
// are moved over in order without blocking, the old channel is closed (a
// consumer holding it sees it drained and closed, then re-reads Output()) and
// the new result is appended. The new channel has cap(old)+10 slots, so the
// transfer cannot block while the write lock excludes other producers.
func (m *Manager) onIndexingResult(res mainline.IndexingResult) {
	m.deliver(res)
}

func (m *Manager) deliver(res Result) {
	m.mu.RLock()
	select {
	case m.output <- res:
		m.mu.RUnlock()
		return
	default:
		m.mu.RUnlock()
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	select {
	case m.output <- res:
		return
	default:
	}

	oldChan := m.output
	newChan := make(chan Result, cap(oldChan)+10)
	m.output = newChan
	for {
		select {
		case oldRes := <-oldChan:
			newChan <- oldRes
		default:
			close(oldChan)
			newChan <- res
			return
		}
	}
}

// RoutingTableNodes is the number of nodes in the routing tables of all
// indexing services, summed (crawler telemetry).
func (m *Manager) RoutingTableNodes() int {
	n := 0
	for _, s := range m.indexingServices {
		if rt, ok := s.(interface{ RoutingTableNodes() int }); ok {
			n += rt.RoutingTableNodes()
		}
	}
	return n
}

func (m *Manager) Terminate() {
	for _, service := range m.indexingServices {
		service.Terminate()
	}
}
