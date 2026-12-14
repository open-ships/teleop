package audit

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/open-ships/teleop"
	"github.com/open-ships/teleop/internal/testutil"
)

func TestLineFramingAtReaderAndRecordLimits(t *testing.T) {
	for _, n := range []int{0, 1, 65534, 65535, 65536, 131072, MaxRecordSize - 1, MaxRecordSize} {
		for _, terminated := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/terminated-%v", n, terminated), func(t *testing.T) {
				data := bytes.Repeat([]byte("x"), n)
				if terminated {
					data = append(data, '\n')
				}
				r := bufio.NewReaderSize(bytes.NewReader(data), 64*1024)
				got, complete, err := nextLine(r)
				if len(data) > MaxRecordSize {
					if !errors.Is(err, ErrRecordTooLarge) {
						t.Fatalf("too large, err=%v", err)
					}
					return
				}
				if complete != terminated || !bytes.Equal(got, data[:n]) || (terminated && err != nil) || (!terminated && !errors.Is(err, io.EOF)) {
					t.Fatalf("len=%d complete=%t err=%v", len(got), complete, err)
				}
			})
		}
	}
}

func TestVerifiedPayloadSurvivesReaderReuse(t *testing.T) {
	var data bytes.Buffer
	pub, priv, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	r := NewRecorder(&data, WithCheckpoints(0, 4), WithSigner(priv))
	var want [][]byte
	for i, n := range []int{3, 4, 65535, 200000, 10, 100, 65536, 6} {
		e := teleop.ObservationEvent{Meta: testButtonEvent(uint64(i + 1)).Meta, Native: teleop.NativeInput{Format: "test", Data: bytes.Repeat([]byte{byte(i + 1)}, n)}}
		canon, err := teleop.FreezeEvent(e)
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, canon.JSON())
		if err := r.RecordCanonical(t.Context(), canon); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	records, v, err := ReadTrusted(bytes.NewReader(data.Bytes()), pub)
	if err != nil || !v.Trusted || len(records) != len(want) {
		t.Fatal(v, err)
	}
	for i, record := range records {
		if !bytes.Equal(record.Payload, want[i]) {
			t.Errorf("payload for event #%d changed", i+1)
		}
	}
}

func BenchmarkNextLine(b *testing.B) {
	for _, n := range []int{600, 4096, 65536, 256 * 1024} {
		b.Run(fmt.Sprintf("%d", n), func(b *testing.B) {
			data := append(bytes.Repeat([]byte{'x'}, n), '\n')
			br := bytes.NewReader(data)
			r := bufio.NewReaderSize(br, 64*1024)
			b.ReportAllocs()
			b.SetBytes(int64(n))
			for b.Loop() {
				br.Reset(data)
				r.Reset(br)
				got, complete, err := nextLine(r)
				if err != nil || !complete || len(got) != n {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkVerify1000SignedEvents reads a complete in-memory log through the same
// signature and callback path used by teleop-verify. Log creation is untimed.
func BenchmarkVerify1000SignedEvents(b *testing.B) {
	var data bytes.Buffer
	public, private, err := GenerateKey()
	if err != nil {
		b.Fatal(err)
	}
	r := NewRecorder(&data, WithCheckpoints(0, 64), WithSigner(private))
	for i := 1; i <= 1000; i++ {
		if err := r.Record(b.Context(), testButtonEvent(uint64(i))); err != nil {
			b.Fatal(err)
		}
	}
	if err := r.Close(); err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(data.Len()))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		got, err := Verify(bytes.NewReader(data.Bytes()), VerifyOptions{RequireFooter: true, PublicKey: public}, func(rec Record) error { return nil })
		if err != nil || got.EventCount != 1000 || !got.Trusted {
			b.Fatal(got, err)
		}
	}
}

func BenchmarkRecordButton(b *testing.B) {
	r := NewRecorder(io.Discard, WithCheckpoints(0, 0))
	defer testutil.Close(b, r)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 1; i <= b.N; i++ {
		if err := r.Record(b.Context(), testButtonEvent(uint64(i))); err != nil {
			b.Fatal(err)
		}
	}
}
