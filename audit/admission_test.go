package audit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/open-ships/teleop"
	"github.com/open-ships/teleop/internal/testutil"
	"github.com/open-ships/teleop/testkit"
)

// RecordCommandSync and Close must not both succeed with unreadable evidence.
func TestRejectRawInvalidUTF8BeforeCommandAdmission(t *testing.T) {
	var out bytes.Buffer
	public, private, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	r := NewRecorder(&out, WithSigner(private))
	source := testkit.NewFakeSource(teleop.Descriptor{}, 1)
	c, err := teleop.NewController(source, teleop.WithAuditSink(r), teleop.WithSynchronousAudit())
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, r)
	defer testutil.Close(t, c)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, cmdErr := c.RecordCommandSync(ctx, teleop.Command{Name: "example", Payload: json.RawMessage{'"', 0xff, '"'}})
	if !errors.Is(cmdErr, teleop.ErrInvalidState) {
		t.Fatalf("malformed command error = %v", cmdErr)
	}
	if _, err := c.RecordCommandSync(ctx, teleop.Command{Name: "valid"}); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	records, _, err := ReadTrusted(&out, public)
	if err != nil {
		t.Fatal(err)
	}
	var commands int
	for _, record := range records {
		if record.Kind == teleop.EventCommand {
			commands++
		}
	}
	if commands != 1 {
		t.Fatalf("got %d recorded commands", commands)
	}
}

// Hash input must represent the text actually serialized to disk.
func TestCheckpointRejectsInvalidUTF8Reason(t *testing.T) {
	var data bytes.Buffer
	_, private, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	r := NewRecorder(&data, WithSigner(private))
	if err := r.Record(t.Context(), testButtonEvent(1)); err != nil {
		t.Fatal(err)
	}
	err = r.Checkpoint("Operator\xff")
	if !errors.Is(err, ErrInvalidEvent) || !errors.Is(r.Close(), ErrInvalidEvent) {
		t.Fatalf("invalid reason error = %v", err)
	}
}

type customKindEvent struct {
	teleop.ButtonEvent
	KindName teleop.EventKind
}

func (e customKindEvent) Kind() teleop.EventKind { return e.KindName }

func TestRecorderRejectsInvalidKind(t *testing.T) {
	var data bytes.Buffer
	r := NewRecorder(&data)
	if err := r.Record(t.Context(), customKindEvent{testButtonEvent(1), teleop.EventKind(string([]byte{255}))}); !errors.Is(err, ErrInvalidEvent) {
		t.Fatalf("bad event kind error = %v", err)
	}
	if err := r.Close(); !errors.Is(err, ErrInvalidEvent) {
		t.Fatalf("Close lost the admission failure: %v", err)
	}
}

func FuzzSignedPayloadRoundTrip(f *testing.F) {
	public, private, err := GenerateKey()
	if err != nil {
		f.Fatal(err)
	}
	for _, seed := range []string{`{"actual":1}`, `{"bad":1,"bad":2}`, `{"big":12345678901234567890}`, `"你好"`, "\"\xff\"", "null"} {
		f.Add([]byte(seed), "手動")
	}
	// Wrapping an event in the disk record adds another level of nesting.
	f.Add([]byte(strings.Repeat("[", 9999)+strings.Repeat("]", 9999)), "depth")
	f.Fuzz(func(t *testing.T, raw []byte, reason string) {
		if len(raw) > 65536 || len(reason) > 4096 {
			t.Skip()
		}
		var data bytes.Buffer
		r := NewRecorder(&data, WithSigner(private), WithCheckpoints(0, 0))
		// Rejected fuzz inputs may already have failed the recorder.
		// Successful admissions check Close explicitly below.
		defer func() { _ = r.Close() }()
		event := teleop.CommandEvent{Meta: testButtonEvent(1).Meta, Command: "command", Payload: json.RawMessage(raw)}
		if err := r.Record(t.Context(), event); err != nil {
			return
		}
		if err := r.Checkpoint(reason); err != nil {
			return
		}
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
		records, v, err := ReadTrusted(bytes.NewReader(data.Bytes()), public)
		if err != nil || !v.Trusted || len(records) != 1 {
			t.Fatalf("trusted round trip err=%v verification=%+v", err, v)
		}
	})
}
