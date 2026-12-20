package eventlog

import (
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"

	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/otlpx"
)

const sampleXML = `<Event xmlns='http://schemas.microsoft.com/win/2004/08/events/event'>
  <System>
    <Provider Name='Service Control Manager' Guid='{555908d1-a6d7-4695-8e1e-26931d2012f4}' EventSourceName='Service Control Manager'/>
    <EventID Qualifiers='49152'>7031</EventID>
    <Version>0</Version><Level>2</Level><Task>0</Task><Opcode>0</Opcode>
    <Keywords>0x8080000000000000</Keywords>
    <TimeCreated SystemTime='2024-01-15T10:00:00.1234567Z'/>
    <EventRecordID>123456</EventRecordID>
    <Correlation ActivityID='{11111111-2222-3333-4444-555555555555}'/>
    <Execution ProcessID='812' ThreadID='9000'/>
    <Channel>System</Channel>
    <Computer>WIN-HOST</Computer>
    <Security UserID='S-1-5-18'/>
  </System>
  <EventData>
    <Data Name='param1'>Print Spooler</Data>
    <Data Name='param2'>1</Data>
    <Data>unnamed &amp; escaped</Data>
  </EventData>
</Event>`

func attrMap(kvs []*commonpb.KeyValue) map[string]any {
	m := map[string]any{}
	for _, kv := range kvs {
		switch v := kv.Value.Value.(type) {
		case *commonpb.AnyValue_StringValue:
			m[kv.Key] = v.StringValue
		case *commonpb.AnyValue_IntValue:
			m[kv.Key] = v.IntValue
		}
	}
	return m
}

func TestToRecord(t *testing.T) {
	e, err := ParseXML(sampleXML)
	if err != nil {
		t.Fatal(err)
	}
	obs := time.Now()
	r := ToRecord(e, "The Print Spooler service terminated unexpectedly.\r\n", obs)
	if r.Body.GetStringValue() != "The Print Spooler service terminated unexpectedly." {
		t.Errorf("body = %q", r.Body.GetStringValue())
	}
	if r.SeverityNumber != logspb.SeverityNumber_SEVERITY_NUMBER_ERROR || r.SeverityText != "ERROR" {
		t.Errorf("severity = %v %s", r.SeverityNumber, r.SeverityText)
	}
	if want := time.Date(2024, 1, 15, 10, 0, 0, 123456700, time.UTC); r.TimeUnixNano != uint64(want.UnixNano()) {
		t.Errorf("time = %v", time.Unix(0, int64(r.TimeUnixNano)))
	}
	a := attrMap(r.Attributes)
	for k, v := range map[string]any{
		"winlog.channel": "System", "winlog.provider.name": "Service Control Manager", "winlog.event_id": int64(7031),
		"winlog.record_id": int64(123456), "winlog.level": int64(2), "winlog.computer": "WIN-HOST",
		"winlog.keywords": "0x8080000000000000", "process.pid": int64(812), "thread.id": int64(9000),
		"winlog.user.sid": "S-1-5-18", "winlog.activity_id": "{11111111-2222-3333-4444-555555555555}",
		"winlog.event_data.param1": "Print Spooler", "winlog.event_data.param3": "unnamed & escaped",
	} {
		if a[k] != v {
			t.Errorf("%s = %v, want %v", k, a[k], v)
		}
	}
	// Without a message table the body falls back to provider, id and data.
	r = ToRecord(e, "", obs)
	if got := r.Body.GetStringValue(); got != "Service Control Manager event 7031: Print Spooler; 1; unnamed & escaped" {
		t.Errorf("fallback body = %q", got)
	}
}

func TestSeverity(t *testing.T) {
	for _, c := range []struct {
		level    uint8
		keywords uint64
		want     string
	}{
		{1, 0, "CRITICAL"},
		{2, 0, "ERROR"},
		{3, 0, "WARN"},
		{4, 0, "INFO"},
		{5, 0, "DEBUG"},
		{0, 0, "INFO"},
		{0, 0x8010000000000000, "AUDIT_FAILURE"},
		{0, 0x8020000000000000, "AUDIT_SUCCESS"},
	} {
		if _, got := Severity(c.level, c.keywords); got != c.want {
			t.Errorf("Severity(%d, %x) = %s, want %s", c.level, c.keywords, got, c.want)
		}
	}
	e, _ := ParseXML(strings.Replace(sampleXML, "<Level>2</Level>", "<Level>0</Level>", 1))
	e.System.Keywords = "0x8010000000000000"
	if r := ToRecord(e, "x", time.Now()); r.SeverityText != "AUDIT_FAILURE" {
		t.Errorf("audit failure = %s", r.SeverityText)
	}
}

func TestParseXMLErrors(t *testing.T) {
	if _, err := ParseXML("<Event><System>"); err == nil {
		t.Error("truncated XML should fail")
	}
	// Bad time falls back to observed; many data fields are capped.
	var b strings.Builder
	b.WriteString("<Event><System><TimeCreated SystemTime='bogus'/></System><EventData>")
	for range 40 {
		b.WriteString("<Data>" + strings.Repeat("v", 2000) + "</Data>")
	}
	b.WriteString("</EventData></Event>")
	e, err := ParseXML(b.String())
	if err != nil {
		t.Fatal(err)
	}
	obs := time.Unix(100, 0)
	r := ToRecord(e, "m", obs)
	if r.TimeUnixNano != uint64(obs.UnixNano()) {
		t.Error("bad time should use observed")
	}
	n := 0
	for _, kv := range r.Attributes {
		if strings.HasPrefix(kv.Key, "winlog.event_data.") {
			n++
			if len(kv.Value.GetStringValue()) > maxValueBytes {
				t.Error("value not truncated")
			}
		}
	}
	if n != maxEventData {
		t.Errorf("event data attrs = %d", n)
	}
}

func TestBookmarksAndResource(t *testing.T) {
	dir := t.TempDir()
	c := New(config.EventLogCollector{Channels: []string{"Application"}}, nil, []*commonpb.KeyValue{otlpx.Str("host.name", "h")}, dir, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if c.Name() != "eventlog" {
		t.Fatal(c.Name())
	}
	if err := c.bookmarks.load(); err != nil {
		t.Fatal("missing file should be fine:", err)
	}
	c.bookmarks.set("Application", "<BookmarkList/>")
	if err := c.bookmarks.save(); err != nil {
		t.Fatal(err)
	}
	c2 := New(config.EventLogCollector{}, nil, nil, dir, nil)
	if err := c2.bookmarks.load(); err != nil || c2.bookmarks.get("Application") != "<BookmarkList/>" {
		t.Fatalf("reload: %v %q", err, c2.bookmarks.get("Application"))
	}
	if filepath.Base(c2.bookmarks.path) != "eventlog.json" {
		t.Error(c2.bookmarks.path)
	}
	r := c.resourceFor("Microsoft-Windows-PowerShell/Operational")
	if otlpx.Get(r.Attributes, "service.name") != "eventlog-microsoft-windows-powershell-operational" || otlpx.Get(r.Attributes, "host.name") != "h" {
		t.Errorf("resource = %v", r.Attributes)
	}
}
