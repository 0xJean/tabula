package sqlcache

import (
	"sync"
	"sync/atomic"
	"unsafe"
)

const maxEntries = 4096

type entry struct {
	data   *byte
	length int
	tag    uint8
	key    string
	err    error
}

type snapshot struct {
	slots []entry
	mask  uintptr
	count int
}

type Cache struct {
	snap atomic.Pointer[snapshot]
	mu   sync.Mutex
}

func hash(data *byte, length int, tag uint8) uintptr {
	h := (uintptr(unsafe.Pointer(data)) >> 4) ^ (uintptr(length) * 0x9e3779b9) ^ (uintptr(tag) * 0x517cc1b7)
	return h ^ (h >> 16)
}

func (s *snapshot) find(data *byte, n int, tag uint8, key string) (bool, error) {
	idx := hash(data, n, tag) & s.mask
	for {
		e := &s.slots[idx]
		if e.data == data && e.length == n && e.tag == tag && e.key == key {
			return true, e.err
		}
		if e.data == nil {
			return false, nil
		}
		idx = (idx + 1) & s.mask
	}
}

func (c *Cache) Lookup(tag uint8, key string) (bool, error) {
	if c == nil {
		return false, nil
	}
	snap, data := c.snap.Load(), unsafe.StringData(key)
	if snap == nil || data == nil {
		return false, nil
	}
	return snap.find(data, len(key), tag, key)
}

func (c *Cache) Store(tag uint8, key string, err error) error {
	data := unsafe.StringData(key)
	if c == nil || data == nil {
		return err
	}
	n := len(key)
	c.mu.Lock()
	defer c.mu.Unlock()
	cur := c.snap.Load()
	if cur != nil {
		if ok, prev := cur.find(data, n, tag, key); ok {
			return prev
		}
		if cur.count >= maxEntries {
			return err
		}
	}
	size := 16
	if cur != nil {
		size = len(cur.slots)
		if (cur.count+1)*2 >= size {
			size *= 2
		}
	}
	mask := uintptr(size - 1)
	slots := make([]entry, size)
	insert := func(e entry) {
		idx := hash(e.data, e.length, e.tag) & mask
		for slots[idx].data != nil {
			idx = (idx + 1) & mask
		}
		slots[idx] = e
	}
	count := 0
	if cur != nil {
		for _, old := range cur.slots {
			if old.data != nil {
				insert(old)
				count++
			}
		}
	}
	insert(entry{data: data, length: n, tag: tag, key: key, err: err})
	c.snap.Store(&snapshot{slots: slots, mask: mask, count: count + 1})
	return err
}
