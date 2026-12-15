package tcpusb

import "sync"

// serviceHandler is implemented by forwarded device services and bridge-local
// intercepted services alike.
type serviceHandler interface {
	Handle(packet *Packet) error
	End()
}

// serviceMap manages active services by their local ID.
type serviceMap struct {
	mu       sync.RWMutex
	services map[uint32]serviceHandler
	count    int
}

// newServiceMap creates a new service map.
func newServiceMap() *serviceMap {
	return &serviceMap{services: make(map[uint32]serviceHandler)}
}

// Insert adds a service to the map.
func (sm *serviceMap) Insert(localID uint32, svc serviceHandler) error {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	if _, exists := sm.services[localID]; exists {
		return ErrServiceExists
	}

	sm.services[localID] = svc
	sm.count++
	return nil
}

// Get retrieves a service by its local ID.
func (sm *serviceMap) Get(localID uint32) serviceHandler {
	sm.mu.RLock()
	defer sm.mu.RUnlock()

	return sm.services[localID]
}

// Remove removes a service from the map.
func (sm *serviceMap) Remove(localID uint32) serviceHandler {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	svc := sm.services[localID]
	if svc != nil {
		delete(sm.services, localID)
		sm.count--
	}
	return svc
}

// Count returns the number of active services.
func (sm *serviceMap) Count() int {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.count
}

// End closes all services.
func (sm *serviceMap) End() {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	for _, svc := range sm.services {
		svc.End()
	}
	sm.services = make(map[uint32]serviceHandler)
	sm.count = 0
}
