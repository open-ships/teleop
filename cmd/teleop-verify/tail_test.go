package main

import (
	"bytes"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/open-ships/teleop"
	"github.com/open-ships/teleop/audit"
)

func TestPartialVerificationReleasesOnlyCleanSignedPrefixes(t *testing.T) {
	pub, priv, err := audit.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	keyPath, logPath := filepath.Join(dir, "public.hex"), filepath.Join(dir, "evidence.jsonl")
	if err := os.WriteFile(keyPath, []byte(hex.EncodeToString(pub)), 0o600); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	rec := audit.NewRecorder(&log, audit.WithSigner(priv), audit.WithCheckpoints(0, 1))
	for seq := 1; seq <= 2; seq++ {
		if err := rec.Record(t.Context(), teleop.ButtonEvent{Meta: teleop.Header{ID: teleop.EventID{Session: teleop.SessionID{1}, Stream: "input", Sequence: uint64(seq)}}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := rec.Close(); err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(log.Bytes(), []byte{'\n'})

	for _, tc := range []struct {
		name       string
		n          int
		tail       string
		wantEvents int
	}{
		{"signed prefix", 3, "", 1},
		{"torn after checkpoint", 3, "{", 0},
		{"unsigned suffix", 4, "", 0},
		{"footer", 6, "", 2},
		{"torn after footer", 6, "{", 0},
		{"whitespace after footer", 6, " ", 0},
		{"record after footer", 6, "{}\n", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := append(bytes.Join(lines[:tc.n], []byte{'\n'}), '\n')
			data = append(data, tc.tail...)
			if err := os.WriteFile(logPath, data, 0600); err != nil {
				t.Fatal(err)
			}
			var out, diag bytes.Buffer
			err := run([]string{"-key", keyPath, "-local-only", "-events", "-partial", logPath}, &out, &diag)
			if (err == nil) != (tc.wantEvents > 0) || bytes.Count(out.Bytes(), []byte(`"type":"event"`)) != tc.wantEvents {
				t.Fatalf("error=%v, output=%s", err, out.Bytes())
			}
			if tc.tail == "{" {
				if records, err := audit.ReadPartial(bytes.NewReader(data)); err != nil || len(records) == 0 {
					t.Fatalf("library recovery failed, got %d records: %v", len(records), err)
				}
				if bytes.Contains(out.Bytes(), []byte(`"Complete":true`)) {
					t.Fatal("claimed complete after tear")
				}
			}
		})
	}
}
