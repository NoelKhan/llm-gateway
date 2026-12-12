package gateway

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"time"
)

// Cache is an exact-match LRU cache of complete upstream responses, keyed
// by endpoint and request body. It never holds partial streams.
type Cache struct {
	cfg CacheConfig
	Now func() time.Time

	mu    sync.Mutex
	ll    *list.List
	items map[string]*list.Element
}

// CachedResponse is a finished response, replayed byte for byte on a hit.
type CachedResponse struct {
	key         string
	expires     time.Time
	Status      int
	ContentType string
	Target      string
	Body        []byte
}

// NewCache returns an empty cache.
func NewCache(cfg CacheConfig) *Cache {
	return &Cache{cfg: cfg, Now: time.Now, ll: list.New(), items: map[string]*list.Element{}}
}

// Enabled reports whether the cache stores anything.
func (c *Cache) Enabled() bool { return c.cfg.MaxEntries > 0 }

// CacheKey hashes the endpoint and the canonical request body.
func CacheKey(endpoint string, canonicalBody []byte) string {
	h := sha256.New()
	h.Write([]byte(endpoint))
	h.Write([]byte{0})
	h.Write(canonicalBody)
	return hex.EncodeToString(h.Sum(nil))
}

// Get returns a fresh entry.
func (c *Cache) Get(key string) (*CachedResponse, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[key]
	if !ok {
		return nil, false
	}
	e := el.Value.(*CachedResponse)
	if c.Now().After(e.expires) {
		c.ll.Remove(el)
		delete(c.items, key)
		return nil, false
	}
	c.ll.MoveToFront(el)
	return e, true
}

// Put stores a response, evicting the least recently used entries.
func (c *Cache) Put(key string, r CachedResponse) {
	if !c.Enabled() || len(r.Body) > c.cfg.MaxBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	r.key = key
	r.expires = c.Now().Add(c.cfg.TTL)
	if el, ok := c.items[key]; ok {
		el.Value = &r
		c.ll.MoveToFront(el)
		return
	}
	c.items[key] = c.ll.PushFront(&r)
	for c.ll.Len() > c.cfg.MaxEntries {
		last := c.ll.Back()
		c.ll.Remove(last)
		delete(c.items, last.Value.(*CachedResponse).key)
	}
}

// Len reports the number of entries.
func (c *Cache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ll.Len()
}
