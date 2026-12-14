// Package testutil provides helpers shared by SDK tests and benchmarks.
package testutil

import (
	"io"
	"testing"
)

// Close reports unexpected cleanup failures without interrupting other defers.
func Close(t testing.TB, closer io.Closer) {
	t.Helper()
	if err := closer.Close(); err != nil {
		t.Errorf("close %T: %v", closer, err)
	}
}
