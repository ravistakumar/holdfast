package engine

import (
	"context"
	"encoding/json"
	"sort"
	"strconv"
	"time"

	"github.com/ravistakumar/holdfast/internal/ulid"
)

// EventInput describes an event to record.
type EventInput struct {
	Type       string          `json:"type" desc:"What kind of event this is. Use a small fixed vocabulary, for example message, tool_call, action, observation, decision, error."`
	Actor      string          `json:"actor,omitempty" desc:"Who or what produced the event, for example user, assistant or agent:planner."`
	Session    string          `json:"session,omitempty" desc:"Groups the events of one run, conversation or task, so they can be read back together."`
	Tool       string          `json:"tool,omitempty" desc:"Tool name, for tool calls."`
	Status     string          `json:"status,omitempty" desc:"Outcome, for example ok or error."`
	DurationMS *int64          `json:"duration_ms,omitempty" desc:"How long the action took, in milliseconds." min:"0"`
	Payload    json.RawMessage `json:"payload,omitempty" desc:"Arbitrary JSON detail, for example {\"input\": ..., \"output\": ...} for a tool call or {\"text\": ...} for a message."`
	Entities   []EntityRef     `json:"entities,omitempty" desc:"Entities this event involves, each given as {id} or {type, name}. Named entities that do not exist yet are created."`
	ParentID   string          `json:"parent_id,omitempty" desc:"ID of the event that caused this one, for example the tool call an observation answers."`
	TS         *time.Time      `json:"ts,omitempty" desc:"When the event happened (RFC 3339). Defaults to now. Set it when recording past events."`
	ID         string          `json:"id,omitempty" desc:"Optional ID of your choosing, to make retries safe: appending an ID that exists fails with already_exists. Generated when omitted."`
}

// EventQuery selects events from the timeline.
type EventQuery struct {
	Types    []string   `json:"types,omitempty" desc:"Only events of these types."`
	Session  string     `json:"session,omitempty" desc:"Only events of this session."`
	Actor    string     `json:"actor,omitempty" desc:"Only events by this actor."`
	Tool     string     `json:"tool,omitempty" desc:"Only events for this tool."`
	Status   string     `json:"status,omitempty" desc:"Only events with this status."`
	Entity   *EntityRef `json:"entity,omitempty" desc:"Only events involving this entity, given as {id} or {type, name}."`
	ParentID string     `json:"parent_id,omitempty" desc:"Only events caused by this event."`
	Since    *time.Time `json:"since,omitempty" desc:"Only events at or after this time (RFC 3339)."`
	Until    *time.Time `json:"until,omitempty" desc:"Only events before this time (RFC 3339)."`
	Order    string     `json:"order,omitempty" desc:"desc returns the newest events first; asc the oldest first." enum:"desc,asc" default:"desc"`
	Limit    int        `json:"limit,omitempty" desc:"Maximum number of events to return." default:"50" min:"1" max:"1000"`
	Cursor   string     `json:"cursor,omitempty" desc:"Pass next_cursor from the previous response to get the next page."`
}

// EventPage is one page of events.
type EventPage struct {
	Events     []Event `json:"events"`
	NextCursor string  `json:"next_cursor,omitempty" desc:"Present when there are more results."`
}

func (e *Engine) checkEventInput(in *EventInput) error {
	if err := checkText("type", in.Type, maxLabelBytes, true); err != nil {
		return err
	}
	for _, f := range []struct{ name, value string }{
		{"actor", in.Actor}, {"session", in.Session}, {"tool", in.Tool}, {"status", in.Status},
	} {
		if err := checkText(f.name, f.value, maxLabelBytes, false); err != nil {
			return err
		}
	}
	if in.ID != "" {
		if err := checkID("id", in.ID); err != nil {
			return err
		}
	}
	if in.ParentID != "" {
		if err := checkID("parent_id", in.ParentID); err != nil {
			return err
		}
	}
	if in.DurationMS != nil && *in.DurationMS < 0 {
		return Errorf(CodeInvalidArgument, "duration_ms must not be negative")
	}
	payload, err := checkJSON("payload", in.Payload, e.limits.MaxPayloadBytes, false)
	if err != nil {
		return err
	}
	in.Payload = payload
	if in.TS != nil {
		ts := in.TS.UTC().Truncate(time.Microsecond)
		if ts.Year() < 1 || ts.Year() > 9999 {
			return Errorf(CodeInvalidArgument, "ts is out of range")
		}
		in.TS = &ts
	}
	return e.checkRefs(in.Entities)
}

// AppendEvent records one event.
func (n *Namespace) AppendEvent(ctx context.Context, in EventInput) (*Event, error) {
	out, err := n.AppendEvents(ctx, []EventInput{in})
	if err != nil {
		return nil, err
	}
	return &out[0], nil
}

// AppendEvents records several events with one disk sync. Either all inputs
// are valid and all are written, or none is.
func (n *Namespace) AppendEvents(ctx context.Context, inputs []EventInput) ([]Event, error) {
	e := n.e
	if len(inputs) == 0 {
		return nil, Errorf(CodeInvalidArgument, "at least one event is required")
	}
	if len(inputs) > e.limits.MaxBatch {
		return nil, Errorf(CodePayloadTooLarge, "%d events in one call; the limit is %d", len(inputs), e.limits.MaxBatch)
	}
	inputs = append([]EventInput(nil), inputs...)
	for i := range inputs {
		inputs[i].Entities = append([]EntityRef(nil), inputs[i].Entities...)
		if err := e.checkEventInput(&inputs[i]); err != nil {
			return nil, itemError(err, i, len(inputs))
		}
	}
	ns, err := e.open(n.name, true)
	if err != nil {
		return nil, err
	}
	w := ns.lockWrites()
	defer w.unlock()
	b, err := ns.begin(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(inputs))
	taken := make(map[string]struct{}, len(inputs))
	for i := range inputs {
		in := &inputs[i]
		id := in.ID
		if id == "" {
			id = ulid.New("evt", b.ts)
		} else if _, dup := taken[id]; dup || b.st.eventByID[id] != nil {
			return nil, itemError(Errorf(CodeAlreadyExists, "event %q already exists", id).With("id", id), i, len(inputs))
		}
		taken[id] = struct{}{}
		ents, err := b.resolveRefs(in.Entities)
		if err != nil {
			return nil, itemError(err, i, len(inputs))
		}
		ev := Event{
			ID: id, Type: in.Type, Actor: in.Actor, Session: in.Session, ParentID: in.ParentID,
			Tool: in.Tool, Status: in.Status, DurationMS: in.DurationMS, Payload: in.Payload,
			Entities: ents, TS: b.ts, Seq: b.nextSeq(),
		}
		if in.TS != nil {
			ev.TS = *in.TS
		}
		if err := b.add(OpEventAppend, ev); err != nil {
			return nil, itemError(err, i, len(inputs))
		}
		ids[i] = id
	}
	if err := b.commit(); err != nil {
		return nil, err
	}
	out := make([]Event, len(ids))
	for i, id := range ids {
		out[i] = ns.st.eventOut(ns.st.eventByID[id])
	}
	if err := w.durable(); err != nil {
		return nil, err
	}
	return out, nil
}

// GetEvent returns one event by ID.
func (r *Reader) GetEvent(id string) (*Event, error) {
	if err := checkID("id", id); err != nil {
		return nil, err
	}
	var out *Event
	err := r.view(func(st *state) {
		if ev := st.eventByID[id]; ev != nil {
			c := st.eventOut(ev)
			out = &c
		}
	})
	if err != nil {
		return nil, err
	}
	if out == nil {
		return nil, Errorf(CodeNotFound, "event %q does not exist", id)
	}
	return out, nil
}

// eventSelect is a validated event query.
type eventSelect struct {
	types        map[string]struct{}
	session      string
	actor        string
	tool         string
	status       string
	parent       string
	entity       *EntityRef
	since, until *time.Time
	asc          bool
	limit        int
	after        *eventPos // resume after this position, in iteration order
}

// eventPos is a position in the timeline.
type eventPos struct {
	ts  time.Time
	seq uint64
}

func (e *Engine) checkEventQuery(q EventQuery) (*eventSelect, error) {
	s := &eventSelect{
		session: q.Session, actor: q.Actor, tool: q.Tool, status: q.Status, parent: q.ParentID,
		since: q.Since, until: q.Until,
		limit: clampLimit(q.Limit, 50, 1000),
	}
	switch q.Order {
	case "", "desc":
	case "asc":
		s.asc = true
	default:
		return nil, Errorf(CodeInvalidArgument, "order %q is not valid; use desc or asc", q.Order)
	}
	if len(q.Types) > 0 {
		s.types = make(map[string]struct{}, len(q.Types))
		for _, t := range q.Types {
			s.types[t] = struct{}{}
		}
	}
	if q.Entity != nil {
		ref := *q.Entity
		if err := e.checkRef(&ref); err != nil {
			return nil, err
		}
		s.entity = &ref
	}
	if q.Cursor != "" {
		parts, err := decodeCursor(q.Cursor, 2)
		if err != nil {
			return nil, err
		}
		ts, err1 := time.Parse(time.RFC3339Nano, parts[0])
		seq, err2 := strconv.ParseUint(parts[1], 10, 64)
		if err1 != nil || err2 != nil {
			return nil, Errorf(CodeInvalidArgument, "cursor is not valid; pass next_cursor from the previous response unchanged")
		}
		s.after = &eventPos{ts, seq}
	}
	return s, nil
}

// listEvents returns the events matching q in the requested order, and the
// position to resume from if more remain.
func (s *state) listEvents(q *eventSelect) (out []Event, next *eventPos) {
	entity := ""
	if q.entity != nil {
		id, ok := s.lookupRef(q.entity)
		if !ok {
			return nil, nil
		}
		entity = id
	}
	// The timeline is sorted, so time bounds and the cursor narrow the scan
	// to a contiguous range [lo, hi) by binary search.
	lo, hi := 0, len(s.events)
	if q.since != nil {
		lo = sort.Search(len(s.events), func(i int) bool { return !s.events[i].TS.Before(*q.since) })
	}
	if q.until != nil {
		hi = sort.Search(len(s.events), func(i int) bool { return !s.events[i].TS.Before(*q.until) })
	}
	if q.after != nil {
		pos := &Event{TS: q.after.ts, Seq: q.after.seq}
		if q.asc {
			// first event strictly after the cursor
			if i := sort.Search(len(s.events), func(i int) bool { return eventBefore(pos, s.events[i]) }); i > lo {
				lo = i
			}
		} else {
			// first event at or after the cursor; everything before it remains
			if i := sort.Search(len(s.events), func(i int) bool { return !eventBefore(s.events[i], pos) }); i < hi {
				hi = i
			}
		}
	}
	match := func(ev *Event) bool {
		if q.types != nil {
			if _, ok := q.types[ev.Type]; !ok {
				return false
			}
		}
		if q.session != "" && ev.Session != q.session ||
			q.actor != "" && ev.Actor != q.actor ||
			q.tool != "" && ev.Tool != q.tool ||
			q.status != "" && ev.Status != q.status ||
			q.parent != "" && ev.ParentID != q.parent {
			return false
		}
		return entity == "" || s.eventHasEntity(ev, entity)
	}
	visit := func(ev *Event) (done bool) {
		if !match(ev) {
			return false
		}
		if len(out) == q.limit {
			last := out[len(out)-1]
			next = &eventPos{last.TS, last.Seq}
			return true
		}
		out = append(out, s.eventOut(ev))
		return false
	}
	if q.asc {
		for i := lo; i < hi; i++ {
			if visit(s.events[i]) {
				break
			}
		}
	} else {
		for i := hi - 1; i >= lo; i-- {
			if visit(s.events[i]) {
				break
			}
		}
	}
	return out, next
}

// ListEvents returns events from the timeline, newest first by default.
func (r *Reader) ListEvents(q EventQuery) (*EventPage, error) {
	sel, err := r.e.checkEventQuery(q)
	if err != nil {
		return nil, err
	}
	page := &EventPage{}
	var next *eventPos
	if err := r.view(func(st *state) { page.Events, next = st.listEvents(sel) }); err != nil {
		return nil, err
	}
	if page.Events == nil {
		page.Events = []Event{}
	}
	if next != nil {
		page.NextCursor = encodeCursor(next.ts.Format(time.RFC3339Nano), strconv.FormatUint(next.seq, 10))
	}
	return page, nil
}
