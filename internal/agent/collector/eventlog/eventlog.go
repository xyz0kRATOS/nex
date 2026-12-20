// Package eventlog collects the Windows Event Log. Each configured channel
// gets a pull subscription (EvtSubscribe); events are rendered as XML,
// formatted with the publisher's message table (EvtFormatMessage) and shipped
// as OTLP log records. A bookmark per channel is persisted so a restarted
// agent resumes after the last shipped event; the first run starts with new
// events only. On other platforms the collector does nothing.
//
// The XML-to-record mapping lives in this file and is tested on every
// platform; the Windows API calls are in eventlog_windows.go.
package eventlog

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"

	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/otlpx"
)

// Sink receives log records (the pipeline implements it).
type Sink interface {
	AddLogs(ctx context.Context, rl []*logspb.ResourceLogs) error
}

const (
	maxEventData   = 32       // event data fields lifted into attributes
	maxValueBytes  = 1 << 10  // per event data value
	maxMessageSize = 64 << 10 // rendered message
)

// Collector reads the configured channels.
type Collector struct {
	cfg       config.EventLogCollector
	sink      Sink
	hostAttrs []*commonpb.KeyValue
	log       *slog.Logger
	bookmarks *bookmarks
}

// New returns an event log collector; dataDir holds the bookmarks.
func New(cfg config.EventLogCollector, sink Sink, hostAttrs []*commonpb.KeyValue, dataDir string, log *slog.Logger) *Collector {
	return &Collector{
		cfg: cfg, sink: sink, hostAttrs: hostAttrs, log: log,
		bookmarks: &bookmarks{path: filepath.Join(dataDir, "eventlog.json"), m: map[string]string{}},
	}
}

// Name implements the agent collector interface.
func (c *Collector) Name() string { return "eventlog" }

// Run collects until ctx is cancelled.
func (c *Collector) Run(ctx context.Context) error { return c.run(ctx) }

// resourceFor is the resource for one channel: service.name is
// "eventlog-<channel>" (lower case, '/' and spaces replaced).
func (c *Collector) resourceFor(channel string) *resourcepb.Resource {
	svc := strings.NewReplacer("/", "-", " ", "-").Replace(strings.ToLower(channel))
	r := &resourcepb.Resource{Attributes: []*commonpb.KeyValue{
		otlpx.Str("service.name", "eventlog-"+svc),
		otlpx.Str("winlog.channel", channel),
	}}
	otlpx.SetMissing(r, c.hostAttrs)
	return r
}

// ------------------------------------------------------------ XML mapping ---

// Event is the subset of the event XML schema nex uses.
type Event struct {
	System struct {
		Provider struct {
			Name string `xml:"Name,attr"`
		} `xml:"Provider"`
		EventID       uint32 `xml:"EventID"`
		Version       uint8  `xml:"Version"`
		Level         uint8  `xml:"Level"`
		Task          uint16 `xml:"Task"`
		Opcode        uint8  `xml:"Opcode"`
		Keywords      string `xml:"Keywords"`
		EventRecordID uint64 `xml:"EventRecordID"`
		TimeCreated   struct {
			SystemTime string `xml:"SystemTime,attr"`
		} `xml:"TimeCreated"`
		Correlation struct {
			ActivityID string `xml:"ActivityID,attr"`
		} `xml:"Correlation"`
		Execution struct {
			ProcessID uint32 `xml:"ProcessID,attr"`
			ThreadID  uint32 `xml:"ThreadID,attr"`
		} `xml:"Execution"`
		Channel  string `xml:"Channel"`
		Computer string `xml:"Computer"`
		Security struct {
			UserID string `xml:"UserID,attr"`
		} `xml:"Security"`
	} `xml:"System"`
	EventData struct {
		Data []struct {
			Name  string `xml:"Name,attr"`
			Value string `xml:",chardata"`
		} `xml:"Data"`
	} `xml:"EventData"`
}

// ParseXML decodes an event rendered with EvtRenderEventXml.
func ParseXML(s string) (Event, error) {
	var e Event
	if err := xml.Unmarshal([]byte(s), &e); err != nil {
		return e, fmt.Errorf("event xml: %w", err)
	}
	return e, nil
}

// Keyword bits for the Security log's audit results.
const (
	keywordAuditFailure = 0x10000000000000
	keywordAuditSuccess = 0x20000000000000
)

// Severity maps an event level (and audit keywords) to OTel severity.
// Level 0 (LogAlways) is used by the Security log, where a failed audit is a
// warning.
func Severity(level uint8, keywords uint64) (logspb.SeverityNumber, string) {
	switch level {
	case 1:
		return logspb.SeverityNumber_SEVERITY_NUMBER_FATAL, "CRITICAL"
	case 2:
		return logspb.SeverityNumber_SEVERITY_NUMBER_ERROR, "ERROR"
	case 3:
		return logspb.SeverityNumber_SEVERITY_NUMBER_WARN, "WARN"
	case 5:
		return logspb.SeverityNumber_SEVERITY_NUMBER_DEBUG, "DEBUG"
	}
	if keywords&keywordAuditFailure != 0 {
		return logspb.SeverityNumber_SEVERITY_NUMBER_WARN, "AUDIT_FAILURE"
	}
	if keywords&keywordAuditSuccess != 0 {
		return logspb.SeverityNumber_SEVERITY_NUMBER_INFO, "AUDIT_SUCCESS"
	}
	return logspb.SeverityNumber_SEVERITY_NUMBER_INFO, "INFO"
}

// ToRecord converts an event and its formatted message (empty if the
// publisher's message table is unavailable) into a log record.
func ToRecord(e Event, message string, observed time.Time) *logspb.LogRecord {
	s := e.System
	keywords, _ := strconv.ParseUint(strings.TrimPrefix(strings.ToLower(s.Keywords), "0x"), 16, 64)
	sev, sevText := Severity(s.Level, keywords)
	ts := observed
	if t, err := time.Parse(time.RFC3339Nano, s.TimeCreated.SystemTime); err == nil {
		ts = t
	}
	attrs := []*commonpb.KeyValue{
		otlpx.Str("winlog.channel", s.Channel),
		otlpx.Str("winlog.provider.name", s.Provider.Name),
		otlpx.Int("winlog.event_id", int64(s.EventID)),
		otlpx.Int("winlog.record_id", int64(s.EventRecordID)), //nolint:gosec // record ids fit
		otlpx.Int("winlog.level", int64(s.Level)),
	}
	if s.Computer != "" {
		attrs = append(attrs, otlpx.Str("winlog.computer", s.Computer))
	}
	if s.Task != 0 {
		attrs = append(attrs, otlpx.Int("winlog.task", int64(s.Task)))
	}
	if s.Opcode != 0 {
		attrs = append(attrs, otlpx.Int("winlog.opcode", int64(s.Opcode)))
	}
	if s.Keywords != "" {
		attrs = append(attrs, otlpx.Str("winlog.keywords", s.Keywords))
	}
	if s.Execution.ProcessID != 0 {
		attrs = append(attrs, otlpx.Int("process.pid", int64(s.Execution.ProcessID)))
	}
	if s.Execution.ThreadID != 0 {
		attrs = append(attrs, otlpx.Int("thread.id", int64(s.Execution.ThreadID)))
	}
	if s.Security.UserID != "" {
		attrs = append(attrs, otlpx.Str("winlog.user.sid", s.Security.UserID))
	}
	if s.Correlation.ActivityID != "" {
		attrs = append(attrs, otlpx.Str("winlog.activity_id", s.Correlation.ActivityID))
	}
	var values []string
	for i, d := range e.EventData.Data {
		v := truncate(strings.TrimSpace(d.Value), maxValueBytes)
		values = append(values, v)
		if i >= maxEventData {
			continue
		}
		name := d.Name
		if name == "" {
			name = "param" + strconv.Itoa(i+1)
		}
		attrs = append(attrs, otlpx.Str("winlog.event_data."+name, v))
	}
	body := strings.TrimSpace(strings.ReplaceAll(message, "\r\n", "\n"))
	if body == "" {
		// No message table (provider uninstalled or remote): fall back to
		// the provider, event id and raw insertion strings.
		body = fmt.Sprintf("%s event %d", s.Provider.Name, s.EventID)
		if len(values) > 0 {
			body += ": " + strings.Join(values, "; ")
		}
	}
	return &logspb.LogRecord{
		TimeUnixNano:         uint64(ts.UnixNano()),
		ObservedTimeUnixNano: uint64(observed.UnixNano()),
		SeverityNumber:       sev,
		SeverityText:         sevText,
		Body:                 otlpx.StrValue(truncate(body, maxMessageSize)),
		Attributes:           attrs,
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// -------------------------------------------------------------- bookmarks ---

// bookmarks persists one bookmark XML per channel, like the file tailer's
// offset checkpoints.
type bookmarks struct {
	path string
	mu   sync.Mutex
	m    map[string]string
}

func (b *bookmarks) load() error {
	data, err := os.ReadFile(b.path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return json.Unmarshal(data, &b.m)
}

func (b *bookmarks) get(channel string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.m[channel]
}

func (b *bookmarks) set(channel, xml string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.m[channel] = xml
}

func (b *bookmarks) save() error {
	b.mu.Lock()
	data, err := json.Marshal(b.m)
	b.mu.Unlock()
	if err != nil {
		return err
	}
	tmp := b.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, b.path)
}
