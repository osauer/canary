// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package flexstatements

import (
	"sync/atomic"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
)

// Derived keeps the last value read from a store's statement projection. The
// projection changes when a report lands, about once a day, while its readers
// ask several times a minute and each decodes megabytes. It takes no lock, so
// two readers that both find it stale both read. The zero value is ready to
// use.
type Derived[T any] struct {
	last atomic.Pointer[derivedValue[T]]
}

type derivedValue[T any] struct {
	core    *corestore.Store
	key     string
	changes uint64
	value   T
}

// Get returns the value read last for key, or calls read when the projection
// may have changed since. key names everything else read depends on. A failed
// read is not kept. Callers share the value and never edit it.
func (d *Derived[T]) Get(core *corestore.Store, key string, read func() (T, error)) (T, error) {
	changes := core.StatementChanges()
	if last := d.last.Load(); last != nil && last.core == core && last.key == key && last.changes == changes {
		return last.value, nil
	}
	value, err := read()
	if err == nil {
		d.last.Store(&derivedValue[T]{core: core, key: key, changes: changes, value: value})
	}
	return value, err
}
