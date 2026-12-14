//go:build linux

package xbox

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/open-ships/teleop"
	"github.com/open-ships/teleop/internal/testutil"
)

// Force the path and permission transitions without relying on a particular
// /dev/input layout or the privileges of the process running the tests.
func TestLinuxOpenRetainsInspectedHandle(t *testing.T) {
	for _, tc := range []struct {
		name                             string
		rumble, denied, replace, changed bool
	}{
		{name: "input only"},
		{name: "upgrade", rumble: true},
		{name: "read only", rumble: true, denied: true},
		{name: "input replacement", replace: true},
		{name: "replacement before upgrade", rumble: true, replace: true},
		{name: "different reported identity", rumble: true, changed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "event0")
			if err := os.WriteFile(path, nil, 0600); err != nil {
				t.Fatal(err)
			}
			var inspected []*os.File
			inspect := func(f *os.File) (linuxDevice, bool, error) {
				inspected = append(inspected, f)
				if tc.replace && len(inspected) == 1 {
					if err := os.Rename(path, path+".old"); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(path, nil, 0600); err != nil {
						t.Fatal(err)
					}
				}
				d := teleop.Descriptor{Name: "Xbox fixture", VendorID: 0x045e}
				d.Capability.Rumble = tc.rumble
				if tc.changed && len(inspected) == 2 {
					d.VendorID = 0x1234
				}
				ranges := map[uint16]linuxAbsInfo{absX: {Value: int32(len(inspected))}}
				return linuxDevice{descriptor: d, ranges: ranges}, true, nil
			}
			upgrade := func(p string, flags int, mode os.FileMode) (*os.File, error) {
				if !tc.rumble || flags != os.O_RDWR {
					t.Fatal("unexpected writable open")
				}
				if tc.denied {
					return nil, os.ErrPermission
				}
				return os.OpenFile(p, flags, mode)
			}
			file, device, err := openLinuxInput(path, inspect, upgrade)
			if tc.replace || tc.changed {
				if file != nil || !errors.Is(err, teleop.ErrUnavailable) {
					t.Fatalf("retained replaced device: %v, %v", file, err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				defer testutil.Close(t, file)
				wantRumble := tc.rumble && !tc.denied
				wantCalls := 1
				if wantRumble {
					wantCalls++
				}
				if len(inspected) != wantCalls || file != inspected[wantCalls-1] ||
					device.descriptor.Capability.Rumble != wantRumble ||
					device.ranges[absX].Value != int32(wantCalls) {
					t.Fatalf("retained handle %v, inspections %d, device %+v", file, len(inspected), device)
				}
				if _, err := file.Stat(); err != nil {
					t.Fatal(err)
				}
			}
			for _, f := range inspected {
				if f != file {
					if _, err := f.Stat(); !errors.Is(err, os.ErrClosed) {
						t.Fatalf("discarded file remains open: %v", err)
					}
				}
			}
		})
	}
}
