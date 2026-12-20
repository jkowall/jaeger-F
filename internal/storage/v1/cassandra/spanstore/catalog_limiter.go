// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package spanstore

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jaegertracing/jaeger/internal/storage/v1/cassandra/spanstore/dbmodel"
)

const (
	// maxServiceNames is the most distinct service names the writer admits into
	// service_names, and the most rows GetServices reads back.
	maxServiceNames = 10000

	// maxOperationsPerService is the most distinct operations the writer admits
	// for one service, and the most rows GetOperations reads back.
	maxOperationsPerService = 10000

	// maxOperationNames bounds the operations tracked across all services, so
	// the limiter cannot hold maxServiceNames*maxOperationsPerService entries.
	maxOperationNames = 100000

	maximumCatalogNameSize = maximumTagKeyOrValueSize
)

var (
	errServiceNameTooLong   = fmt.Errorf("service name must be shorter than %d bytes", maximumCatalogNameSize)
	errOperationNameTooLong = fmt.Errorf("operation name must be shorter than %d bytes", maximumCatalogNameSize)
	errTooManyServices      = fmt.Errorf("refusing new service name: %d distinct service names already admitted", maxServiceNames)
	errTooManyOperations    = errors.New("refusing new operation name: too many distinct operation names already admitted")
)

type operationKey struct {
	service string
	kind    string
	name    string
}

// catalogLimiter decides which service and operation names a span may add to
// the service_names and operation_names tables. A name stays admitted until it
// has not been seen for ttl (forever if ttl is zero); a new name is refused
// while its table is at capacity.
type catalogLimiter struct {
	mu            sync.Mutex
	ttl           time.Duration
	timeNow       func() time.Time
	services      map[string]time.Time
	operations    map[operationKey]time.Time
	opsPerService map[string]int
	// nextPurge is the earliest time any admitted name can expire.
	nextPurge time.Time
}

func newCatalogLimiter(ttl time.Duration) *catalogLimiter {
	return &catalogLimiter{
		ttl:           ttl,
		timeNow:       time.Now,
		services:      map[string]time.Time{},
		operations:    map[operationKey]time.Time{},
		opsPerService: map[string]int{},
	}
}

func (l *catalogLimiter) admit(op dbmodel.Operation) error {
	if len(op.ServiceName) >= maximumCatalogNameSize {
		return errServiceNameTooLong
	}
	if len(op.OperationName) >= maximumCatalogNameSize {
		return errOperationNameTooLong
	}
	key := operationKey{service: op.ServiceName, kind: op.SpanKind, name: op.OperationName}

	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.timeNow()
	if l.refusal(key) != nil {
		l.purgeExpired(now)
	}
	if err := l.refusal(key); err != nil {
		return err
	}
	if _, ok := l.operations[key]; !ok {
		l.opsPerService[key.service]++
	}
	l.services[key.service] = now
	l.operations[key] = now
	return nil
}

func (l *catalogLimiter) refusal(key operationKey) error {
	if _, ok := l.services[key.service]; !ok && len(l.services) >= maxServiceNames {
		return errTooManyServices
	}
	if _, ok := l.operations[key]; ok {
		return nil
	}
	if l.opsPerService[key.service] >= maxOperationsPerService {
		return fmt.Errorf("%w: service has %d", errTooManyOperations, maxOperationsPerService)
	}
	if len(l.operations) >= maxOperationNames {
		return fmt.Errorf("%w: %d across all services", errTooManyOperations, maxOperationNames)
	}
	return nil
}

// purgeExpired drops names not seen for ttl. A service is refreshed with each
// of its operations, so an expired service has no unexpired operations.
func (l *catalogLimiter) purgeExpired(now time.Time) {
	if l.ttl == 0 || !now.After(l.nextPurge) {
		return
	}
	cutoff := now.Add(-l.ttl)
	for name, seen := range l.services {
		if seen.Before(cutoff) {
			delete(l.services, name)
		}
	}
	var oldest time.Time
	for key, seen := range l.operations {
		if seen.Before(cutoff) {
			delete(l.operations, key)
			l.opsPerService[key.service]--
			if l.opsPerService[key.service] == 0 {
				delete(l.opsPerService, key.service)
			}
			continue
		}
		if oldest.IsZero() || seen.Before(oldest) {
			oldest = seen
		}
	}
	l.nextPurge = oldest.Add(l.ttl)
}
