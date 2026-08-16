package store

import (
	"fmt"
	"sync"
)

// PartsInventory manages locked (reserved) and available spare-parts stock
// per battery cabin. Locking is a two-phase operation: Lock reserves stock,
// then Confirm consumes it or Release returns it.
type PartsInventory struct {
	mu     sync.Mutex
	stock  map[string]map[string]int // cabin -> part -> total registered
	locked map[string]map[string]int // cabin -> part -> currently reserved
}

// NewPartsInventory creates an empty inventory.
func NewPartsInventory() *PartsInventory {
	return &PartsInventory{
		stock:  make(map[string]map[string]int),
		locked: make(map[string]map[string]int),
	}
}

// Register adds count units of part for the given cabin.
func (p *PartsInventory) Register(cabin, part string, count int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stock[cabin] == nil {
		p.stock[cabin] = make(map[string]int)
	}
	p.stock[cabin][part] += count
}

// Available returns the unlocked quantity of a part for a cabin.
func (p *PartsInventory) Available(cabin, part string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stock[cabin] == nil {
		return 0
	}
	total := p.stock[cabin][part]
	locked := 0
	if p.locked[cabin] != nil {
		locked = p.locked[cabin][part]
	}
	if total-locked < 0 {
		return 0
	}
	return total - locked
}

// Lock reserves the requested parts for a cabin. Returns an error if any
// part has insufficient available stock. This is the first phase of the
// two-phase parts commitment.
func (p *PartsInventory) Lock(cabin string, parts map[string]int) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	// Validate all before mutating.
	for part, qty := range parts {
		if qty <= 0 {
			continue
		}
		total := 0
		if p.stock[cabin] != nil {
			total = p.stock[cabin][part]
		}
		locked := 0
		if p.locked[cabin] != nil {
			locked = p.locked[cabin][part]
		}
		if total-locked < qty {
			return fmt.Errorf("insufficient stock: cabin=%s part=%s need=%d available=%d", cabin, part, qty, total-locked)
		}
	}
	// Apply locks.
	if p.locked[cabin] == nil {
		p.locked[cabin] = make(map[string]int)
	}
	for part, qty := range parts {
		if qty <= 0 {
			continue
		}
		p.locked[cabin][part] += qty
	}
	return nil
}

// Confirm permanently consumes previously locked parts, decrementing both
// the locked and total stock.
func (p *PartsInventory) Confirm(cabin string, parts map[string]int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stock[cabin] == nil {
		p.stock[cabin] = make(map[string]int)
	}
	if p.locked[cabin] == nil {
		p.locked[cabin] = make(map[string]int)
	}
	for part, qty := range parts {
		if qty <= 0 {
			continue
		}
		p.stock[cabin][part] -= qty
		p.locked[cabin][part] -= qty
		if p.stock[cabin][part] < 0 {
			p.stock[cabin][part] = 0
		}
		if p.locked[cabin][part] < 0 {
			p.locked[cabin][part] = 0
		}
	}
}

// Release returns previously locked parts to available stock.
func (p *PartsInventory) Release(cabin string, parts map[string]int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.locked[cabin] == nil {
		return
	}
	for part, qty := range parts {
		if qty <= 0 {
			continue
		}
		p.locked[cabin][part] -= qty
		if p.locked[cabin][part] < 0 {
			p.locked[cabin][part] = 0
		}
	}
}

// StockSnapshot returns a map of cabin -> part -> available for inspection.
func (p *PartsInventory) StockSnapshot() map[string]map[string]int {
	p.mu.Lock()
	defer p.mu.Unlock()
	result := make(map[string]map[string]int)
	for cabin, parts := range p.stock {
		result[cabin] = make(map[string]int)
		for part, total := range parts {
			locked := 0
			if p.locked[cabin] != nil {
				locked = p.locked[cabin][part]
			}
			avail := total - locked
			if avail < 0 {
				avail = 0
			}
			result[cabin][part] = avail
		}
	}
	return result
}
