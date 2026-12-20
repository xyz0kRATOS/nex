//go:build windows

package eventlog

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
	"unsafe"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	"golang.org/x/sys/windows"
)

// Supported reports whether this platform has a Windows Event Log.
const Supported = true

var (
	wevtapi                      = windows.NewLazySystemDLL("wevtapi.dll")
	procEvtSubscribe             = wevtapi.NewProc("EvtSubscribe")
	procEvtNext                  = wevtapi.NewProc("EvtNext")
	procEvtRender                = wevtapi.NewProc("EvtRender")
	procEvtClose                 = wevtapi.NewProc("EvtClose")
	procEvtCreateBookmark        = wevtapi.NewProc("EvtCreateBookmark")
	procEvtUpdateBookmark        = wevtapi.NewProc("EvtUpdateBookmark")
	procEvtOpenPublisherMetadata = wevtapi.NewProc("EvtOpenPublisherMetadata")
	procEvtFormatMessage         = wevtapi.NewProc("EvtFormatMessage")
)

var scope = &commonpb.InstrumentationScope{Name: "nex-agent/eventlog"}

type evtHandle uintptr

// Flag values from winevt.h.
const (
	evtSubscribeToFutureEvents     = 1
	evtSubscribeStartAfterBookmark = 3
	evtRenderEventXML              = 1
	evtRenderBookmark              = 2
	evtFormatMessageEvent          = 1

	// The message was formatted but some insertion strings were missing.
	errEvtUnresolvedValueInsert = windows.Errno(15029)
	errInvalidOperation         = windows.Errno(4317) // ERROR_INVALID_OPERATION
)

const (
	batchSize       = 64
	pollTimeout     = 500 // ms
	maxPublishers   = 256
	bookmarkSaveDur = 5 * time.Second
)

func evtClose(h evtHandle) {
	if h != 0 {
		_, _, _ = procEvtClose.Call(uintptr(h))
	}
}

func subscribe(signal windows.Handle, channel string, bookmark evtHandle, flags uint32) (evtHandle, error) {
	ch, err := windows.UTF16PtrFromString(channel)
	if err != nil {
		return 0, err
	}
	q, _ := windows.UTF16PtrFromString("*")
	r, _, e := procEvtSubscribe.Call(0, uintptr(signal), uintptr(unsafe.Pointer(ch)), uintptr(unsafe.Pointer(q)), //nolint:gosec // pointer argument to a wevtapi call
		uintptr(bookmark), 0, 0, uintptr(flags))
	if r == 0 {
		return 0, e
	}
	return evtHandle(r), nil
}

func createBookmark(xml string) (evtHandle, error) {
	var p uintptr
	if xml != "" {
		s, err := windows.UTF16PtrFromString(xml)
		if err != nil {
			return 0, err
		}
		p = uintptr(unsafe.Pointer(s)) //nolint:gosec // pointer argument to a wevtapi call
	}
	r, _, e := procEvtCreateBookmark.Call(p)
	if r == 0 {
		return 0, e
	}
	return evtHandle(r), nil
}

// render returns an event or bookmark as XML.
func render(h evtHandle, flags uint32, buf *[]uint16) (string, error) {
	for range 2 {
		var used, count uint32
		var ptr uintptr
		if len(*buf) > 0 {
			ptr = uintptr(unsafe.Pointer(&(*buf)[0])) //nolint:gosec // pointer argument to a wevtapi call
		}
		r, _, e := procEvtRender.Call(0, uintptr(h), uintptr(flags), uintptr(len(*buf)*2), ptr,
			uintptr(unsafe.Pointer(&used)), uintptr(unsafe.Pointer(&count))) //nolint:gosec // pointer argument to a wevtapi call
		if r != 0 {
			return windows.UTF16ToString((*buf)[:used/2]), nil
		}
		if !errors.Is(e, windows.ERROR_INSUFFICIENT_BUFFER) {
			return "", e
		}
		*buf = make([]uint16, used/2+1)
	}
	return "", errors.New("EvtRender: buffer keeps growing")
}

// formatMessage renders the event's message from the publisher's message
// table; "" when it cannot.
func formatMessage(pub, event evtHandle, buf *[]uint16) string {
	if pub == 0 {
		return ""
	}
	for range 2 {
		var used uint32
		var ptr uintptr
		if len(*buf) > 0 {
			ptr = uintptr(unsafe.Pointer(&(*buf)[0])) //nolint:gosec // pointer argument to a wevtapi call
		}
		r, _, e := procEvtFormatMessage.Call(uintptr(pub), uintptr(event), 0, 0, 0, evtFormatMessageEvent,
			uintptr(len(*buf)), ptr, uintptr(unsafe.Pointer(&used))) //nolint:gosec // pointer argument to a wevtapi call
		switch {
		case r != 0, errors.Is(e, errEvtUnresolvedValueInsert):
			if used == 0 || int(used) > len(*buf) {
				return ""
			}
			return windows.UTF16ToString((*buf)[:used])
		case errors.Is(e, windows.ERROR_INSUFFICIENT_BUFFER):
			if used > maxMessageSize {
				used = maxMessageSize
			}
			*buf = make([]uint16, used+1)
		default:
			return "" // message not found, publisher gone, ...
		}
	}
	return ""
}

func (c *Collector) run(ctx context.Context) error {
	if err := wevtapi.Load(); err != nil {
		c.log.Warn("windows event log unavailable", "err", err)
		<-ctx.Done()
		return nil
	}
	if err := c.bookmarks.load(); err != nil {
		c.log.Warn("event log bookmarks unreadable; starting with new events", "err", err)
	}
	var wg sync.WaitGroup
	for _, ch := range c.cfg.Channels {
		wg.Go(func() { c.follow(ctx, ch) })
	}
	tick := time.NewTicker(bookmarkSaveDur)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			wg.Wait()
			if err := c.bookmarks.save(); err != nil {
				c.log.Warn("save event log bookmarks", "err", err)
			}
			return nil
		case <-tick.C:
			if err := c.bookmarks.save(); err != nil {
				c.log.Warn("save event log bookmarks", "err", err)
			}
		}
	}
}

// follow subscribes to one channel, retrying while it cannot (for example
// Security without administrator rights, or a channel that does not exist).
func (c *Collector) follow(ctx context.Context, channel string) {
	backoff := 10 * time.Second
	warned := false
	for ctx.Err() == nil {
		err := c.followOnce(ctx, channel)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			hint := ""
			if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
				hint = "the Security channel needs an administrator or LocalSystem account"
			}
			if !warned {
				c.log.Warn("event log channel unavailable; retrying", "channel", channel, "err", err, "hint", hint)
				warned = true
			}
		}
		t := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		backoff = min(backoff*2, 5*time.Minute)
	}
}

func (c *Collector) followOnce(ctx context.Context, channel string) error {
	signal, err := windows.CreateEvent(nil, 1, 1, nil)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(signal) //nolint:errcheck // best effort

	prev := c.bookmarks.get(channel)
	bm, err := createBookmark(prev)
	if err != nil && prev != "" {
		c.log.Warn("event log bookmark invalid; starting with new events", "channel", channel, "err", err)
		prev = ""
		bm, err = createBookmark("")
	}
	if err != nil {
		return fmt.Errorf("create bookmark: %w", err)
	}
	defer evtClose(bm)

	flags := uint32(evtSubscribeToFutureEvents)
	var subBM evtHandle
	if prev != "" {
		flags, subBM = evtSubscribeStartAfterBookmark, bm
	}
	sub, err := subscribe(signal, channel, subBM, flags)
	if err != nil {
		return err
	}
	defer evtClose(sub)
	c.log.Info("reading windows event log", "channel", channel, "resume", prev != "")

	res := c.resourceFor(channel)
	pubs := map[string]evtHandle{}
	defer func() {
		for _, h := range pubs {
			evtClose(h)
		}
	}()
	xmlBuf := make([]uint16, 8<<10)
	msgBuf := make([]uint16, 4<<10)
	handles := make([]evtHandle, batchSize)

	for {
		_, err := windows.WaitForSingleObject(signal, pollTimeout)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		// Drain everything available, whether or not the event fired: a
		// signal raised between the last EvtNext and ResetEvent is not lost.
		for {
			var returned uint32
			r, _, e := procEvtNext.Call(uintptr(sub), batchSize, uintptr(unsafe.Pointer(&handles[0])), 0, 0, //nolint:gosec // pointer argument to a wevtapi call
				uintptr(unsafe.Pointer(&returned))) //nolint:gosec // pointer argument to a wevtapi call
			if r == 0 {
				// A pull subscription with nothing pending may also report
				// ERROR_INVALID_OPERATION (as other Event Log readers observe).
				if errors.Is(e, windows.ERROR_NO_MORE_ITEMS) || errors.Is(e, windows.ERROR_TIMEOUT) ||
					errors.Is(e, errInvalidOperation) {
					break
				}
				return fmt.Errorf("EvtNext: %w", e)
			}
			recs := make([]*logspb.LogRecord, 0, returned)
			now := time.Now()
			for _, h := range handles[:returned] {
				if rec := c.convert(h, pubs, &xmlBuf, &msgBuf, now); rec != nil {
					recs = append(recs, rec)
				}
				_, _, _ = procEvtUpdateBookmark.Call(uintptr(bm), uintptr(h))
				evtClose(h)
			}
			if err := c.ship(ctx, res, recs); err != nil {
				return nil // shutting down; the bookmark was not advanced
			}
			if xml, err := render(bm, evtRenderBookmark, &xmlBuf); err == nil {
				c.bookmarks.set(channel, xml)
			}
		}
		_ = windows.ResetEvent(signal)
	}
}

func (c *Collector) convert(h evtHandle, pubs map[string]evtHandle, xmlBuf, msgBuf *[]uint16, now time.Time) *logspb.LogRecord {
	x, err := render(h, evtRenderEventXML, xmlBuf)
	if err != nil {
		c.log.Debug("render event", "err", err)
		return nil
	}
	e, err := ParseXML(x)
	if err != nil {
		c.log.Debug("parse event", "err", err)
		return nil
	}
	return ToRecord(e, formatMessage(c.publisher(pubs, e.System.Provider.Name), h, msgBuf), now)
}

// publisher opens (and caches) a provider's metadata for message formatting.
// Failures are cached too, so a missing provider is not retried per event.
func (c *Collector) publisher(pubs map[string]evtHandle, name string) evtHandle {
	if name == "" {
		return 0
	}
	if h, ok := pubs[name]; ok {
		return h
	}
	if len(pubs) >= maxPublishers {
		for k, h := range pubs {
			evtClose(h)
			delete(pubs, k)
		}
	}
	p, err := windows.UTF16PtrFromString(name)
	if err != nil {
		pubs[name] = 0
		return 0
	}
	r, _, _ := procEvtOpenPublisherMetadata.Call(0, uintptr(unsafe.Pointer(p)), 0, 0, 0) //nolint:gosec // pointer argument to a wevtapi call
	pubs[name] = evtHandle(r)
	return evtHandle(r)
}

func (c *Collector) ship(ctx context.Context, res *resourcepb.Resource, recs []*logspb.LogRecord) error {
	if len(recs) == 0 {
		return nil
	}
	return c.sink.AddLogs(ctx, []*logspb.ResourceLogs{{
		Resource:  res,
		ScopeLogs: []*logspb.ScopeLogs{{Scope: scope, LogRecords: recs}},
	}})
}
