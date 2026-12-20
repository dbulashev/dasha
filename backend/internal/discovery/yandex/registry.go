package yandex

import "sync"

// The discovery engine owns each SDK's lifecycle; the registry only stores references.
type Registry struct {
	mu   sync.RWMutex
	sdks map[string]*SDK // key: folder_id
}

func NewRegistry() *Registry {
	return &Registry{
		mu:   sync.RWMutex{},
		sdks: make(map[string]*SDK),
	}
}

func (r *Registry) Register(folderID string, sdk *SDK) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.sdks[folderID] = sdk
}

func (r *Registry) Get(folderID string) (*SDK, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	sdk, ok := r.sdks[folderID]

	return sdk, ok
}
