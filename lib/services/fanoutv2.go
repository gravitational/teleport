/*
 * Teleport
 * Copyright (C) 2023  Gravitational, Inc.
 *
 * This program is free software: you can redistribute it and/or modify
 * it under the terms of the GNU Affero General Public License as published by
 * the Free Software Foundation, either version 3 of the License, or
 * (at your option) any later version.
 *
 * This program is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU Affero General Public License for more details.
 *
 * You should have received a copy of the GNU Affero General Public License
 * along with this program.  If not, see <http://www.gnu.org/licenses/>.
 */

package services

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/gravitational/trace"
	"github.com/jonboulle/clockwork"

	"github.com/gravitational/teleport/api/types"
	"github.com/gravitational/teleport/lib/itertools/stream"
	"github.com/gravitational/teleport/lib/scopes"
	fb "github.com/gravitational/teleport/lib/utils/fanoutbuffer"
)

var errFanoutReset = errors.New("event fanout system reset")

var errFanoutClosed = errors.New("event fanout system closed")

var errWatcherClosed = errors.New("event watcher closed")

type FanoutV2Config struct {
	Capacity    uint64
	GracePeriod time.Duration
	Clock       clockwork.Clock
}

func (c *FanoutV2Config) SetDefaults() {
	if c.Capacity == 0 {
		c.Capacity = 1024
	}

	if c.GracePeriod == 0 {
		// the most frequent periodic writes happen once per minute. a grace period of 59s is a
		// reasonable default, since a cursor that can't catch up within 59s is likely to continue
		// to fall further behind.
		c.GracePeriod = 59 * time.Second
	}

	if c.Clock == nil {
		c.Clock = clockwork.NewRealClock()
	}
}

// FanoutV2 is a drop-in replacement for Fanout that offers a different set of performance characteristics. It
// supports variable-size buffers to better accommodate large spikes in event load, but it does so at the cost
// of higher levels of context-switching since all readers are notified of all events as well as higher baseline
// memory usage due to relying on a large shared buffer.
type FanoutV2 struct {
	cfg    FanoutV2Config
	rw     sync.RWMutex
	buf    *fb.Buffer[fanoutV2Entry]
	init   *fanoutV2Init
	closed bool
}

// NewFanoutV2 allocates a new fanout instance.
func NewFanoutV2(cfg FanoutV2Config) *FanoutV2 {
	cfg.SetDefaults()
	f := &FanoutV2{
		cfg: cfg,
	}
	f.setup()
	return f
}

// fanoutV2Subscription is a cursor registered with a fanout instance. Creating
// a subscription synchronously establishes the point from which events will be
// observed, while iteration over the subscription may start later.
type fanoutV2Subscription struct {
	cursor *fb.Cursor[fanoutV2Entry]
	init   *fanoutV2Init
	watch  types.Watch
}

func (f *FanoutV2) subscribe(watch types.Watch) (*fanoutV2Subscription, error) {
	f.rw.RLock()
	defer f.rw.RUnlock()

	if f.closed {
		return nil, errFanoutClosed
	}

	return &fanoutV2Subscription{
		cursor: f.buf.NewCursor(),
		init:   f.init,
		watch:  watch,
	}, nil
}

func (s *fanoutV2Subscription) stream(ctx context.Context) stream.Stream[types.Event] {
	return func(yield func(types.Event, error) bool) {
		defer s.cursor.Close()

		initEvent, err := fanoutV2InitEvent(ctx, s.init, s.watch)
		if err != nil {
			yield(types.Event{}, trace.Wrap(err))
			return
		}
		if !yield(initEvent, nil) {
			return
		}

		var rbuf [16]fanoutV2Entry
		for {
			// read a new batch of events into the read buffer
			n, err := s.cursor.Read(ctx, rbuf[:])
			if err != nil {
				if errors.Is(err, fb.ErrBufferClosed) {
					err = errFanoutReset
				}
				yield(types.Event{}, err)
				return
			}

			// emit the events that match our specific watch parameters
			for _, entry := range rbuf[:n] {
				event, ok, err := matchFanoutEntry(entry, s.watch)
				if err != nil {
					yield(types.Event{}, trace.Wrap(err))
					return
				}
				if !ok {
					continue
				}
				if !yield(event, nil) {
					return
				}
			}
		}
	}
}

// Stats returns a snapshot of the fanout's buffer state.
func (f *FanoutV2) Stats() fb.Stats {
	f.rw.RLock()
	defer f.rw.RUnlock()
	return f.buf.Stats()
}

// NewStream gets a new event stream. The provided context will form the basis of
// the stream's close context. The stream registers with the fanout when iteration
// begins and must be consumed in order to release its underlying cursor.
func (f *FanoutV2) NewStream(ctx context.Context, watch types.Watch) stream.Stream[types.Event] {
	if err := types.ValidateWatch(watch); err != nil {
		return stream.Fail[types.Event](err)
	}

	return func(yield func(types.Event, error) bool) {
		subscription, err := f.subscribe(watch)
		if err != nil {
			yield(types.Event{}, trace.Wrap(err))
			return
		}

		subscription.stream(ctx)(yield)
	}
}

func (f *FanoutV2) NewWatcher(ctx context.Context, watch types.Watch) (types.Watcher, error) {
	if err := types.ValidateWatch(watch); err != nil {
		return nil, trace.Wrap(err)
	}

	// Register the subscription before returning so that events emitted after
	// NewWatcher returns cannot be missed while the watcher goroutine starts.
	subscription, err := f.subscribe(watch)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	ctx, cancel := context.WithCancel(ctx)
	w := &streamWatcher{
		cancel: cancel,
		events: make(chan types.Event, 16),
		// note that we don't use ctx.Done() because we want to wait until
		// we've finished stream closure and extracted the resulting error
		// before signaling watcher closure.
		done: make(chan struct{}),
	}

	go w.run(ctx, subscription.stream(ctx))

	return w, nil
}

type streamWatcher struct {
	cancel context.CancelFunc
	events chan types.Event
	done   chan struct{}
	emux   sync.Mutex
	err    error
}

func (w *streamWatcher) run(ctx context.Context, events stream.Stream[types.Event]) {
	defer close(w.done)

	for event, err := range events {
		if err != nil {
			w.emux.Lock()
			w.err = err
			w.emux.Unlock()
			return
		}

		select {
		case w.events <- event:
		case <-ctx.Done():
			return
		}
	}
}

func (w *streamWatcher) Events() <-chan types.Event {
	return w.events
}

func (w *streamWatcher) Done() <-chan struct{} {
	return w.done
}

func (w *streamWatcher) Close() error {
	w.cancel()
	return nil
}

func (w *streamWatcher) Error() error {
	w.emux.Lock()
	defer w.emux.Unlock()
	if w.err != nil {
		return w.err
	}

	select {
	case <-w.Done():
		return errWatcherClosed
	default:
		return nil
	}
}

func (f *FanoutV2) Emit(events ...types.Event) {
	f.rw.RLock()
	defer f.rw.RUnlock()
	if !f.init.isInit() {
		panic("Emit called on uninitialized fanout instance")
	}

	if f.closed {
		// emit racing with close is fairly common with how we
		// use this type, so its best to ignore it.
		return
	}

	// batch-process events to minimize the need to acquire the
	// fanout buffer's write lock (batching writes has a non-trivial
	// impact on fanout buffer benchmarks due to each cursor needing
	// to acquire the read lock individually).
	var ebuf [16]fanoutV2Entry
	for len(events) > 0 {
		n := min(len(events), len(ebuf))
		for i := range n {
			ebuf[i] = newFanoutV2Entry(events[i])
		}
		f.buf.Append(ebuf[:n]...)
		events = events[n:]
	}
}

func (f *FanoutV2) Reset() {
	f.rw.Lock()
	defer f.rw.Unlock()
	if f.closed {
		return
	}
	f.teardown(errFanoutReset)
	f.setup()
}

func (f *FanoutV2) Close() error {
	f.rw.Lock()
	defer f.rw.Unlock()
	if f.closed {
		return nil
	}
	f.teardown(errFanoutClosed)
	f.closed = true
	return nil
}

func (f *FanoutV2) setup() {
	f.init = newFanoutV2Init()
	f.buf = fb.NewBuffer[fanoutV2Entry](fb.Config{
		Capacity:    f.cfg.Capacity,
		GracePeriod: f.cfg.GracePeriod,
		Clock:       f.cfg.Clock,
	})
}

func (f *FanoutV2) teardown(err error) {
	f.init.setErr(err)
	f.buf.Close()
}

func (f *FanoutV2) SetInit(kinds []types.WatchKind) {
	f.rw.RLock()
	defer f.rw.RUnlock()

	km := make(map[resourceKind]types.WatchKind, len(kinds))
	for _, kind := range kinds {
		km[resourceKind{kind: kind.Kind, subKind: kind.SubKind}] = kind
	}
	f.init.setInit(km)
}

// fanoutV2InitEvent waits for fanout initialization and builds an appropriate init event.
func fanoutV2InitEvent(ctx context.Context, init *fanoutV2Init, watch types.Watch) (types.Event, error) {
	confirmedKinds, err := init.wait(ctx)
	if err != nil {
		return types.Event{}, trace.Wrap(err)
	}

	validKinds := make([]types.WatchKind, 0, len(watch.Kinds))
	for _, requested := range watch.Kinds {
		k := resourceKind{kind: requested.Kind, subKind: requested.SubKind}
		if configured, ok := confirmedKinds[k]; !ok || !configured.Contains(requested) {
			if watch.AllowPartialSuccess {
				continue
			}
			return types.Event{}, trace.BadParameter("resource type %q is not supported by this event stream", requested.Kind)
		}
		validKinds = append(validKinds, requested)
	}

	if len(validKinds) == 0 {
		return types.Event{}, trace.BadParameter("none of the requested resources are supported by this fanoutWatcher")
	}

	return types.Event{Type: types.OpInit, Resource: types.NewWatchStatus(validKinds)}, nil
}

// matchFanoutEntry checks an entry against the provided watch parameters, returning
// the event to emit (with or without secrets) and whether it matched.
func matchFanoutEntry(entry fanoutV2Entry, watch types.Watch) (event types.Event, ok bool, err error) {
	if entry.Event.Resource == nil {
		// events with no associated resources are special cases (e.g. OpUnreliable), and are
		// emitted to all watchers.
		return entry.Event, true, nil
	}

	for _, kind := range watch.Kinds {
		match, err := kind.Matches(entry.Event)
		if err != nil {
			return types.Event{}, false, trace.Wrap(err)
		}

		if !match {
			continue
		}

		// scope filtering is applied here rather than inside kind.Matches because the scope-matching
		// logic lives in lib/scopes, which the api/types package that defines Matches cannot import.
		if !WatchKindMatchesScope(kind, entry.Event.Resource) {
			continue
		}

		if kind.LoadSecrets {
			return entry.EventWithSecrets, true, nil
		}
		return entry.Event, true, nil
	}

	return types.Event{}, false, nil
}

// WatchKindMatchesScope reports whether the given resource satisfies the watch kind's scope filter. A
// nil scope filter matches everything. The resource's scope is read via the optional GetScope accessor
// (implemented by scoped resources and the Resource153 legacy adapter); resources that are not scope-aware
// report an empty scope, which scopes.MatchScope treats as unscoped.
//
// This is the scope-filtering counterpart to [types.WatchKind.Matches] and must be applied by every
// event source that honors watch kinds (the fanout and the local backend event parsers), so that a
// scope filter selects the same set of events regardless of which source serves the watch.
//
// TODO(fspmarshall/scopes): at some point it may be worth moving core scope-matching logic to api
// so that we can fold this functionality back into [WatchKind.Matches].
func WatchKindMatchesScope(kind types.WatchKind, resource types.Resource) bool {
	if kind.ScopeFilter == nil {
		return true
	}

	var scope string
	if scoped, ok := resource.(interface{ GetScope() string }); ok {
		scope = scoped.GetScope()
	}

	return scopes.MatchScope(kind.ScopeFilter.ToProto(), scope)
}

// fanoutV2Entry is the underlying buffer entry that is fanned out to all
// cursors. Individual streams decide if they care about the version of the
// event with or without secrets based on their parameters.
type fanoutV2Entry struct {
	Event            types.Event
	EventWithSecrets types.Event
}

func newFanoutV2Entry(event types.Event) fanoutV2Entry {
	return fanoutV2Entry{
		Event:            filterEventSecrets(event),
		EventWithSecrets: event,
	}
}

func filterEventSecrets(event types.Event) types.Event {
	if r, ok := event.Resource.(types.ResourceWithSecrets); ok {
		event.Resource = r.WithoutSecrets()
	}

	// WebSessions do not implement the ResourceWithSecrets interface.
	if r, ok := event.Resource.(types.WebSession); ok {
		event.Resource = r.WithoutSecrets()
	}

	return event
}

type resourceKind struct {
	kind    string
	subKind string
}

// fanoutV2Init is a helper for blocking on and distributing the init event for a fanout
// instance. It uses a channel as both the init signal and a memory barrier to ensure
// good concurrent performance, and it is allocated behind a pointer so that it can be
// easily termianted and replaced during resets, ensuring that we don't need to handle
// edge-cases around old streams observing the wrong event/error.
type fanoutV2Init struct {
	once  sync.Once
	ch    chan struct{}
	kinds map[resourceKind]types.WatchKind
	err   error
}

func newFanoutV2Init() *fanoutV2Init {
	return &fanoutV2Init{
		ch: make(chan struct{}),
	}
}

func (i *fanoutV2Init) setInit(kinds map[resourceKind]types.WatchKind) {
	i.once.Do(func() {
		i.kinds = kinds
		close(i.ch)
	})
}

func (i *fanoutV2Init) setErr(err error) {
	i.once.Do(func() {
		i.err = err
		close(i.ch)
	})
}

func (i *fanoutV2Init) wait(ctx context.Context) (kinds map[resourceKind]types.WatchKind, err error) {
	select {
	case <-i.ch:
		return i.kinds, i.err
	case <-ctx.Done():
		return nil, trace.Wrap(ctx.Err())
	}
}

func (i *fanoutV2Init) isInit() bool {
	select {
	case <-i.ch:
		return true
	default:
		return false
	}
}
