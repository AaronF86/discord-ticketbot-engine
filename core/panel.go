package core

import "sync"

type Panel struct {
	ID          string
	Name        string
	Description string
	Workflow    *Workflow
	Metrics     []MetricSchema

	Vars map[string]string

	MaxTickets int

	DMTranscript bool

	// Thread opens this panel's tickets as private threads in a parent text
	// channel instead of as channels in a category. The parent is the server
	// config entry keyed by the panel's ID (there's no fallback to "default",
	// which is a category). Threads have no permission overwrites: who's in a
	// ticket is who's a member of its thread, plus anyone with Manage Threads
	// on the parent. Everyone who may open one needs View Channel and Send
	// Messages in Threads on the parent.
	Thread bool
}

type PanelRegistry struct {
	mu     sync.RWMutex
	panels map[string]*Panel
}

func NewPanelRegistry() *PanelRegistry {
	return &PanelRegistry{panels: make(map[string]*Panel)}
}

func (r *PanelRegistry) Register(p *Panel) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.panels[p.ID] = p
}

func (r *PanelRegistry) Get(id string) (*Panel, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.panels[id]
	return p, ok
}

func (r *PanelRegistry) All() []*Panel {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*Panel, 0, len(r.panels))
	for _, p := range r.panels {
		out = append(out, p)
	}
	return out
}
