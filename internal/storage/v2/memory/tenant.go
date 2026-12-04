// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package memory

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/internal/jptrace"
	"github.com/jaegertracing/jaeger/internal/servicehops"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

var errInvalidMaxTraces = errors.New("max traces must be greater than zero")

// Tenant is an in-memory store of traces for a single tenant
type Tenant struct {
	mu     sync.RWMutex
	config *Configuration

	ids        map[pcommon.TraceID]int // maps trace id to index in traces[]
	traces     []traceAndId            // ring buffer to store traces
	mostRecent int                     // position in traces[] of the most recently added trace
	index      spanIndex               // the spans in traces[] by start time

	services   map[string]struct{}
	operations map[string]map[tracestore.Operation]struct{}
}

type traceAndId struct {
	id        pcommon.TraceID
	trace     ptrace.Traces
	startTime time.Time
	endTime   time.Time
	bounds    spanBounds
}

// matchedSpan is a matching span with its resource and scope. Its key is held in buffers of its
// own, so a span the page turns away leaves its matchedSpan free to rank the next span.
type matchedSpan struct {
	key          sortingKey
	values       [][maxSortValueSize]byte
	fields       spanFields
	resourceSpan ptrace.ResourceSpans
	scopeSpan    ptrace.ScopeSpans
	span         ptrace.Span
}

func newMatchedSpan(terms int) *matchedSpan {
	return &matchedSpan{key: make(sortingKey, terms), values: make([][maxSortValueSize]byte, terms)}
}

func (m *matchedSpan) set(ctx filterCtx, order []tracestore.SpanSortOrder, resourceSpan ptrace.ResourceSpans, scopeSpan ptrace.ScopeSpans) {
	fillSortingKey(m.key, m.values, ctx, order)
	m.fields = readSpanFields(ctx.span)
	m.resourceSpan = resourceSpan
	m.scopeSpan = scopeSpan
	m.span = ctx.span
}

// matchedTrace is a matching trace with its sort key.
type matchedTrace struct {
	key   traceKey
	entry traceAndId
}

func (t traceAndId) traceIsBetweenStartAndEnd(startTime time.Time, endTime time.Time) bool {
	for _, span := range jptrace.SpanIter(t.trace) {
		spanStart := span.StartTimestamp().AsTime()
		if endTime.IsZero() {
			if spanStart.After(startTime) {
				return true
			}
		} else if spanStart.After(startTime) && spanStart.Before(endTime) {
			return true
		}
	}
	return false
}

func newTenant(cfg *Configuration) *Tenant {
	return &Tenant{
		config:     cfg,
		ids:        make(map[pcommon.TraceID]int),
		traces:     make([]traceAndId, cfg.MaxTraces),
		mostRecent: -1,
		services:   map[string]struct{}{},
		operations: map[string]map[tracestore.Operation]struct{}{},
	}
}

func (t *Tenant) storeTraces(tracesById map[pcommon.TraceID]ptrace.ResourceSpansSlice) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for traceId, sameTraceIDResourceSpan := range tracesById {
		var startTime time.Time
		var endTime time.Time
		var bounds spanBounds
		for _, resourceSpan := range sameTraceIDResourceSpan.All() {
			serviceName := getServiceNameFromResource(resourceSpan.Resource())
			if serviceName != "" {
				t.services[serviceName] = struct{}{}
			}
			for _, scopeSpan := range resourceSpan.ScopeSpans().All() {
				for _, span := range scopeSpan.Spans().All() {
					if serviceName != "" {
						operation := tracestore.Operation{
							Name:     span.Name(),
							SpanKind: fromOTELSpanKind(span.Kind()),
						}
						if _, ok := t.operations[serviceName]; !ok {
							t.operations[serviceName] = make(map[tracestore.Operation]struct{})
						}
						t.operations[serviceName][operation] = struct{}{}
					}
					if startTime.IsZero() || span.StartTimestamp().AsTime().Before(startTime) {
						startTime = span.StartTimestamp().AsTime()
					}
					if endTime.IsZero() || span.EndTimestamp().AsTime().After(endTime) {
						endTime = span.EndTimestamp().AsTime()
					}
					bounds.add(span)
				}
			}
		}
		if index, ok := t.ids[traceId]; ok {
			stored := t.traces[index].trace.ResourceSpans()
			appended := stored.Len()
			sameTraceIDResourceSpan.MoveAndAppendTo(stored)
			if startTime.Before(t.traces[index].startTime) {
				t.traces[index].startTime = startTime
			}
			if endTime.After(t.traces[index].endTime) {
				t.traces[index].endTime = endTime
			}
			t.traces[index].bounds.merge(bounds)
			t.indexSpans(index, appended, t.index.insert)
			continue
		}
		traces := ptrace.NewTraces()
		sameTraceIDResourceSpan.MoveAndAppendTo(traces.ResourceSpans())
		t.mostRecent = (t.mostRecent + 1) % len(t.traces)
		// if there is already a trace in lastEvicted position, remove its ID from ids map
		if !t.traces[t.mostRecent].id.IsEmpty() {
			delete(t.ids, t.traces[t.mostRecent].id)
			t.indexSpans(t.mostRecent, 0, t.index.remove)
		}
		// update the ring with the trace id
		t.ids[traceId] = t.mostRecent
		t.traces[t.mostRecent] = traceAndId{
			id:        traceId,
			trace:     traces,
			startTime: startTime,
			endTime:   endTime,
			bounds:    bounds,
		}
		t.indexSpans(t.mostRecent, 0, t.index.insert)
	}
}

// indexSpans calls update with the index entry of each span of the trace at traces[slot] that
// belongs to its resource spans from the first-th on.
func (t *Tenant) indexSpans(slot int, first int, update func(spanEntry)) {
	resourceSpans := t.traces[slot].trace.ResourceSpans()
	for r := first; r < resourceSpans.Len(); r++ {
		scopeSpans := resourceSpans.At(r).ScopeSpans()
		for s := 0; s < scopeSpans.Len(); s++ {
			spans := scopeSpans.At(s).Spans()
			for i := 0; i < spans.Len(); i++ {
				update(spanEntry{
					start:    int64(spans.At(i).StartTimestamp()), //nolint:gosec // G115: appendSortValue reads it the same way.
					slot:     int32(slot),                         //nolint:gosec // G115: traces[] holds at most MaxTraces, a uint32.
					resource: int32(r),                            //nolint:gosec // G115: pdata slices are indexed by int.
					scope:    int32(s),
					span:     int32(i),
				})
			}
		}
	}
}

// spanAt returns the span an index entry locates, with its resource and scope.
func (t *Tenant) spanAt(e spanEntry) (ptrace.ResourceSpans, ptrace.ScopeSpans, ptrace.Span) {
	resourceSpan := t.traces[e.slot].trace.ResourceSpans().At(int(e.resource))
	scopeSpan := resourceSpan.ScopeSpans().At(int(e.scope))
	return resourceSpan, scopeSpan, scopeSpan.Spans().At(int(e.span))
}

// findTraceAndIds returns references to the traces the store holds, not copies,
// so that FindTraceIDs pays nothing for trace data it discards. Anything that
// hands the traces to a reader must pass them through cloneTrace first.
func (t *Tenant) findTraceAndIds(query tracestore.TraceQueryParams) ([]traceAndId, error) {
	if query.SearchDepth == 0 || query.SearchDepth > t.config.MaxTraces {
		return nil, errInvalidSearchDepth
	}
	filter, err := prepareFilter(query.Filter)
	if err != nil {
		return nil, err
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	traceAndIds := make([]traceAndId, 0, query.SearchDepth)
	n := len(t.traces)
	for i := range t.traces {
		if uint64(len(traceAndIds)) == uint64(query.SearchDepth) {
			break
		}
		index := (t.mostRecent - i + n) % n
		traceById := t.traces[index]
		if traceById.id.IsEmpty() {
			// Finding an empty ID means we reached a gap in the ring buffer
			// that has not yet been filled with traces.
			break
		}
		if validTrace(traceById.trace, query, filter) {
			traceAndIds = append(traceAndIds, traceById)
		}
	}
	return traceAndIds, nil
}

// findSpans returns one page of the spans, across all traces, that start
// within [query.StartTimeMin, query.StartTimeMax] (a zero bound is unbounded)
// and match query.Filter. Matches are sorted by sortingKey; the page starts after
// the cursor `after` (at the beginning when nil) and holds at most
// query.Pagination.PageSize spans. A zero PageSize, which SpanQueryParams can
// carry since it holds Pagination by value, gets tracestore.MaxPageSize, as does
// a larger one; the query service always sets one (RFC 0016 §6). The
// returned cursor ends the page if more matches remain, and is nil otherwise.
// Each span is copied with its own resource and scope, since one result can
// hold spans from many traces and resources (RFC 0016), so the result shares
// nothing with the store.
//
// query.Filter is prepared once, before any span is visited, rather than per
// span: its shape and its regular expressions are static properties of the
// filter, not something that can vary span to span.
//
// The page is selected while the spans are visited, so the search keeps at most
// one page of matches and never sorts more than that, however many spans match.
// When the order puts start time first, as the default order does, the spans are
// visited through the tenant's span index from the cursor or the edge of the time
// range on, and the search stops once no span left can reach the page. Under any
// other order the traces are visited from the most recently written, and a trace
// whose bounds show that none of its spans starts within the time range, follows
// the cursor, or can displace a span from a page already settled is passed over
// without reading its spans.
func (t *Tenant) findSpans(query tracestore.SpanQueryParams, after *cursor[sortingKey]) (ptrace.Traces, *cursor[sortingKey], error) {
	filter, err := prepareFilter(query.Filter)
	if err != nil {
		return ptrace.Traces{}, nil, err
	}
	selector := pageSelector[*matchedSpan, sortingKey]{
		keyOf:   func(m *matchedSpan) sortingKey { return m.key },
		compare: compareSortingKeys(query.OrderBy),
		after:   after,
		size:    pageSizeBound(query.Pagination.PageSize),
	}
	order, byFields := fieldOrderOf(query.OrderBy)
	byFields = byFields && len(order) > 0
	var resume spanFields
	byCursor := false
	if byFields && after != nil {
		resume, byCursor = decodeSpanFields(after.key, order)
	}
	least, greatest, inRange := startRange(query.StartTimeMin, query.StartTimeMax)
	var spare *matchedSpan
	consider := func(resourceSpan ptrace.ResourceSpans, scopeSpan ptrace.ScopeSpans, span ptrace.Span) {
		if !spanStartsWithin(span, query.StartTimeMin, query.StartTimeMax) ||
			!matchesFilter(filter, resourceSpan.Resource(), scopeSpan.Scope(), span,
				resourceSpan.SchemaUrl(), scopeSpan.SchemaUrl()) {
			return
		}
		ctx := filterCtx{
			resource:          resourceSpan.Resource(),
			scope:             scopeSpan.Scope(),
			span:              span,
			resourceSchemaURL: resourceSpan.SchemaUrl(),
			scopeSchemaURL:    scopeSpan.SchemaUrl(),
		}
		if spare == nil {
			spare = newMatchedSpan(len(query.OrderBy))
		}
		spare.set(ctx, query.OrderBy, resourceSpan, scopeSpan)
		spare = selector.offer(spare)
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	switch {
	case !inRange:
	case byFields && order[0].field == fieldStartTime && order[0].descending:
		from := greatest
		if byCursor {
			from = min(from, resume.start)
		}
		t.index.descend(from, func(e spanEntry) bool {
			if settled, ok := selector.settled(); e.start < least || ok && e.start < settled.fields.start {
				return false
			}
			consider(t.spanAt(e))
			return true
		})
	case byFields && order[0].field == fieldStartTime:
		from := least
		if byCursor {
			from = max(from, resume.start)
		}
		t.index.ascend(from, func(e spanEntry) bool {
			if settled, ok := selector.settled(); e.start > greatest || ok && e.start > settled.fields.start {
				return false
			}
			consider(t.spanAt(e))
			return true
		})
	default:
		// passOver reports whether no span of the trace can be on the page.
		passOver := func(bounds *spanBounds) bool {
			if !bounds.startsWithin(query.StartTimeMin, query.StartTimeMax) {
				return true
			}
			if !byFields {
				return false
			}
			if byCursor {
				if last := bounds.last(order); compareFields(order, &last, &resume) < 0 {
					return true
				}
			}
			settled, ok := selector.settled()
			if !ok {
				return false
			}
			first := bounds.first(order)
			return compareFields(order, &first, &settled.fields) > 0
		}
		n := len(t.traces)
		for i := range n {
			entry := &t.traces[(t.mostRecent-i+n)%n]
			if entry.id.IsEmpty() || passOver(&entry.bounds) {
				continue
			}
			for _, resourceSpan := range entry.trace.ResourceSpans().All() {
				for _, scopeSpan := range resourceSpan.ScopeSpans().All() {
					for _, span := range scopeSpan.Spans().All() {
						consider(resourceSpan, scopeSpan, span)
					}
				}
			}
		}
	}
	matches, last := selector.page()
	result := ptrace.NewTraces()
	for _, m := range matches {
		rs := result.ResourceSpans().AppendEmpty()
		m.resourceSpan.Resource().CopyTo(rs.Resource())
		rs.SetSchemaUrl(m.resourceSpan.SchemaUrl())
		ss := rs.ScopeSpans().AppendEmpty()
		m.scopeSpan.Scope().CopyTo(ss.Scope())
		ss.SetSchemaUrl(m.scopeSpan.SchemaUrl())
		m.span.CopyTo(ss.Spans().AppendEmpty())
	}
	// CopyTo assembles the page but shares bytes-valued attributes with the store (see
	// cloneTrace), so the assembled page is copied a second time, deeply, before a caller
	// may modify it.
	result, err = cloneTrace(result)
	if err != nil {
		return ptrace.Traces{}, nil, err
	}
	return result, last, nil
}

// findTraceAndIdsPage is findTraceAndIds for a query with Pagination: the
// matching traces sorted by traceKey, starting after the cursor `after` (at
// the beginning when nil), at most PageSize of them and never more than
// tracestore.MaxPageSize. The returned cursor ends the page if more matches
// remain, and is nil otherwise. Like findTraceAndIds it returns references, not
// copies, and like findSpans it keeps at most one page of matches.
func (t *Tenant) findTraceAndIdsPage(query tracestore.TraceQueryParams, after *cursor[traceKey]) ([]traceAndId, *cursor[traceKey], error) {
	if query.Pagination.PageSize <= 0 {
		return nil, nil, fmt.Errorf("%w: page size must be greater than 0", tracestore.ErrPaginationInvalid)
	}
	filter, err := prepareFilter(query.Filter)
	if err != nil {
		return nil, nil, err
	}
	selector := pageSelector[matchedTrace, traceKey]{
		keyOf:   func(m matchedTrace) traceKey { return m.key },
		compare: compareTraceKeys,
		after:   after,
		size:    pageSizeBound(query.Pagination.PageSize),
	}
	least, greatest, inRange := startRange(query.StartTimeMin, query.StartTimeMax)
	if !inRange {
		return []traceAndId{}, nil, nil
	}
	// The spans are visited by descending start time as traceKey orders it, an unsigned
	// timestamp, while the index orders the same nanoseconds signed: the starts the index puts
	// below zero come first, then the rest. A trace is ranked by its whole key when one of its
	// spans is first visited. Any trace not yet visited that can still follow the cursor has a
	// key that starts no later than the span being visited, so once the page is settled on a key
	// that starts later than that span, no trace left can reach the page.
	visited := make(map[int32]struct{})
	visit := func(floor int64) func(spanEntry) bool {
		return func(e spanEntry) bool {
			settled, ok := selector.settled()
			if e.start < floor || ok && pcommon.Timestamp(e.start) < settled.key.startTime { //nolint:gosec // G115: the unsigned reading traceKey uses.
				return false
			}
			if _, seen := visited[e.slot]; seen {
				return true
			}
			visited[e.slot] = struct{}{}
			entry := &t.traces[e.slot]
			if startTime, ok := latestMatchingSpanStart(entry.trace, query, filter); ok {
				selector.offer(matchedTrace{key: traceKey{startTime: startTime, traceID: entry.id}, entry: *entry})
			}
			return true
		}
	}
	// Spans that start after the cursor's key, read unsigned, all precede it.
	aboveZero, belowZero, visitBelowZero := greatest, min(greatest, -1), true
	if after != nil {
		if resume := int64(after.key.startTime); resume < 0 { //nolint:gosec // G115: the signed reading the index uses.
			belowZero = min(belowZero, resume)
		} else {
			aboveZero, visitBelowZero = min(aboveZero, resume), false
		}
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	if visitBelowZero && belowZero >= least {
		t.index.descend(belowZero, visit(least))
	}
	if aboveZero >= max(least, 0) {
		t.index.descend(aboveZero, visit(max(least, 0)))
	}
	matches, last := selector.page()
	traceAndIds := make([]traceAndId, len(matches))
	for i := range matches {
		traceAndIds[i] = matches[i].entry
	}
	return traceAndIds, last, nil
}

func spanStartsWithin(span ptrace.Span, startTimeMin, startTimeMax time.Time) bool {
	startTime := span.StartTimestamp().AsTime()
	if !startTimeMin.IsZero() && startTime.Before(startTimeMin) {
		return false
	}
	if !startTimeMax.IsZero() && startTime.After(startTimeMax) {
		return false
	}
	return true
}

// getTraces returns references to the traces the store holds, not copies; see
// findTraceAndIds. Callers must clone before handing them to a reader.
func (t *Tenant) getTraces(traceIds ...tracestore.GetTraceParams) []ptrace.Traces {
	t.mu.RLock()
	defer t.mu.RUnlock()
	traces := make([]ptrace.Traces, 0)
	for i := range traceIds {
		index, ok := t.ids[traceIds[i].TraceID]
		if ok {
			traces = append(traces, t.traces[index].trace)
		}
	}
	return traces
}

func (t *Tenant) getDependencies(query depstore.QueryParameters) ([]model.DependencyLink, error) {
	if query.StartTime.IsZero() {
		return nil, errors.New("start time is required")
	}
	if !query.EndTime.IsZero() && query.EndTime.Before(query.StartTime) {
		return nil, errors.New("end time must be greater than start time")
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	if !servicehops.DependencyGraphGate.IsEnabled() {
		return t.dependenciesByServiceNameChange(query), nil
	}
	var graph servicehops.DependencyGraph
	for _, index := range t.ids {
		traceWithTime := t.traces[index]
		if traceWithTime.traceIsBetweenStartAndEnd(query.StartTime, query.EndTime) {
			graph.AddTrace(traceWithTime.trace)
		}
	}
	return graph.DependencyLinks(), nil
}

// dependenciesByServiceNameChange is the rule that the store used before RFC
// 0023: one call for each span whose parent has a different service name. It
// runs while servicehops.DependencyGraphGate is disabled, and it is deleted
// when the gate becomes Stable. The caller holds the read lock.
func (t *Tenant) dependenciesByServiceNameChange(query depstore.QueryParameters) []model.DependencyLink {
	deps := map[string]*model.DependencyLink{}
	for _, index := range t.ids {
		traceWithTime := t.traces[index]
		if !traceWithTime.traceIsBetweenStartAndEnd(query.StartTime, query.EndTime) {
			continue
		}
		for _, resourceSpan := range traceWithTime.trace.ResourceSpans().All() {
			for _, scopeSpan := range resourceSpan.ScopeSpans().All() {
				for _, span := range scopeSpan.Spans().All() {
					if span.ParentSpanID().IsEmpty() {
						continue
					}
					spanServiceName := getServiceNameFromResource(resourceSpan.Resource())
					parentSpanServiceName, found := findServiceNameWithSpanId(traceWithTime.trace, span.ParentSpanID())
					if !found || parentSpanServiceName == spanServiceName {
						continue
					}
					depKey := parentSpanServiceName + "&&&" + spanServiceName
					if _, ok := deps[depKey]; !ok {
						deps[depKey] = &model.DependencyLink{
							Parent:    parentSpanServiceName,
							Child:     spanServiceName,
							CallCount: 1,
						}
					} else {
						deps[depKey].CallCount++
					}
				}
			}
		}
	}
	retMe := make([]model.DependencyLink, 0, len(deps))
	for _, dep := range deps {
		retMe = append(retMe, *dep)
	}
	return retMe
}

func findServiceNameWithSpanId(trace ptrace.Traces, spanId pcommon.SpanID) (string, bool) {
	for _, resourceSpan := range trace.ResourceSpans().All() {
		for _, scopeSpan := range resourceSpan.ScopeSpans().All() {
			for _, span := range scopeSpan.Spans().All() {
				if span.SpanID() == spanId {
					return getServiceNameFromResource(resourceSpan.Resource()), true
				}
			}
		}
	}
	return "", false
}

// validTrace reports whether any span of the trace matches the query.
func validTrace(td ptrace.Traces, query tracestore.TraceQueryParams, filter preparedFilter) bool {
	matched := false
	forEachMatchingSpan(td, query, filter, func(ptrace.Span) bool {
		matched = true
		return false
	})
	return matched
}

// latestMatchingSpanStart returns the latest start time among the trace's
// matching spans, and false if none matches.
func latestMatchingSpanStart(td ptrace.Traces, query tracestore.TraceQueryParams, filter preparedFilter) (pcommon.Timestamp, bool) {
	var latest pcommon.Timestamp
	matched := false
	forEachMatchingSpan(td, query, filter, func(span ptrace.Span) bool {
		matched = true
		latest = max(latest, span.StartTimestamp())
		return true
	})
	return latest, matched
}

// forEachMatchingSpan calls visit on each span of the trace that matches the
// query, stopping when visit returns false.
func forEachMatchingSpan(td ptrace.Traces, query tracestore.TraceQueryParams, filter preparedFilter, visit func(ptrace.Span) bool) {
	for _, resourceSpan := range td.ResourceSpans().All() {
		// query.ServiceName is always empty when query.Filter is set (the two are
		// mutually exclusive, enforced before a Reader ever sees the query), so this
		// resource pre-check is a no-op for a filter query rather than something
		// validSpan's filter branch needs to duplicate.
		if !validResource(resourceSpan.Resource(), query) {
			continue
		}
		for _, scopeSpan := range resourceSpan.ScopeSpans().All() {
			for _, span := range scopeSpan.Spans().All() {
				if validSpan(resourceSpan.Resource(), scopeSpan.Scope(), span, query, filter,
					resourceSpan.SchemaUrl(), scopeSpan.SchemaUrl()) && !visit(span) {
					return
				}
			}
		}
	}
}

func validResource(resource pcommon.Resource, query tracestore.TraceQueryParams) bool {
	return query.ServiceName == "" || query.ServiceName == getServiceNameFromResource(resource)
}

func validSpan(
	resource pcommon.Resource, scope pcommon.InstrumentationScope, span ptrace.Span, query tracestore.TraceQueryParams,
	filter preparedFilter, resourceSchemaURL, scopeSchemaURL string,
) bool {
	if query.Filter != nil {
		// The structured filter is a complete alternative to every predicate field
		// below it (ServiceName, OperationName, Attributes, the duration bounds), not
		// one more thing to combine with them (enforced by EnsureFilterStandsAlone
		// before a Reader ever sees the query), so it fully replaces this function's
		// legacy path rather than adding to it. The time range stays a query-level
		// bound on FindTraces regardless of which predicate model is in play.
		return spanStartsWithin(span, query.StartTimeMin, query.StartTimeMax) &&
			matchesFilter(filter, resource, scope, span, resourceSchemaURL, scopeSchemaURL)
	}

	resourceAttributes := resource.Attributes()
	if query.OperationName != "" && query.OperationName != span.Name() {
		return false
	}

	if !spanStartsWithin(span, query.StartTimeMin, query.StartTimeMax) {
		return false
	}
	duration := span.EndTimestamp().AsTime().Sub(span.StartTimestamp().AsTime())
	if query.DurationMin != 0 && duration < query.DurationMin {
		return false
	}
	if query.DurationMax != 0 && duration > query.DurationMax {
		return false
	}

	if errAttribute, ok := query.Attributes.Get(errorAttribute); ok {
		errorVal, valid := errorQueryValue(errAttribute)
		if !valid {
			return false
		}
		// error=true matches only Error spans; error=false is its complement — every
		// span that is not an error, i.e. Ok *and* the default Unset status. Requiring
		// Ok here would drop Unset spans, which are the common case, so error=false
		// would return almost nothing.
		if errorVal && span.Status().Code() != ptrace.StatusCodeError {
			return false
		}
		if !errorVal && span.Status().Code() == ptrace.StatusCodeError {
			return false
		}
	}

	if statusAttr, ok := query.Attributes.Get("span.status"); ok {
		expectedStatus := spanStatusFromString(statusAttr.AsString())
		if expectedStatus != span.Status().Code() {
			return false
		}
	}

	if kindAttr, ok := query.Attributes.Get("span.kind"); ok {
		expectedKind := spanKindFromString(kindAttr.AsString())
		if expectedKind != span.Kind() {
			return false
		}
	}

	if scopeNameAttr, ok := query.Attributes.Get("scope.name"); ok {
		if scopeNameAttr.AsString() != scope.Name() {
			return false
		}
	}

	if scopeVersionAttr, ok := query.Attributes.Get("scope.version"); ok {
		if scopeVersionAttr.AsString() != scope.Version() {
			return false
		}
	}

	for key, val := range query.Attributes.All() {
		if key == errorAttribute ||
			key == "span.status" ||
			key == "span.kind" ||
			key == "scope.name" ||
			key == "scope.version" {
			continue
		}

		if resourceKey, ok := strings.CutPrefix(key, "resource."); ok {
			if !matchAttributes(resourceKey, val, resourceAttributes) {
				return false
			}
			continue
		}

		if !findKeyValInTrace(key, val, resourceAttributes, scope.Attributes(), span) {
			return false
		}
	}

	return true
}

func matchAttributes(key string, val pcommon.Value, attrs pcommon.Map) bool {
	if queryValue, ok := attrs.Get(key); ok {
		return queryValue.AsString() == val.AsString()
	}
	return false
}

func findKeyValInTrace(key string, val pcommon.Value, resourceAttributes pcommon.Map, scopeAttributes pcommon.Map, span ptrace.Span) bool {
	tagsMatched := matchAttributes(key, val, span.Attributes()) || matchAttributes(key, val, scopeAttributes) || matchAttributes(key, val, resourceAttributes)
	if tagsMatched {
		return true
	}
	for _, event := range span.Events().All() {
		if matchAttributes(key, val, event.Attributes()) {
			return true
		}
	}
	for _, link := range span.Links().All() {
		if matchAttributes(key, val, link.Attributes()) {
			return true
		}
	}
	return tagsMatched
}

func fromOTELSpanKind(kind ptrace.SpanKind) string {
	if kind == ptrace.SpanKindUnspecified {
		return ""
	}
	return strings.ToLower(kind.String())
}

func errorQueryValue(attr pcommon.Value) (value bool, valid bool) {
	switch attr.Type() {
	case pcommon.ValueTypeBool:
		return attr.Bool(), true
	case pcommon.ValueTypeStr:
		val, err := strconv.ParseBool(attr.Str())
		if err != nil {
			return false, false
		}
		return val, true
	default:
		return false, false
	}
}

func spanStatusFromString(statusStr string) ptrace.StatusCode {
	switch strings.ToUpper(statusStr) {
	case "OK":
		return ptrace.StatusCodeOk
	case "ERROR":
		return ptrace.StatusCodeError
	default:
		return ptrace.StatusCodeUnset
	}
}

func spanKindFromString(kindStr string) ptrace.SpanKind {
	switch strings.ToUpper(kindStr) {
	case "CLIENT":
		return ptrace.SpanKindClient
	case "SERVER":
		return ptrace.SpanKindServer
	case "PRODUCER":
		return ptrace.SpanKindProducer
	case "CONSUMER":
		return ptrace.SpanKindConsumer
	case "INTERNAL":
		return ptrace.SpanKindInternal
	default:
		return ptrace.SpanKindUnspecified
	}
}
