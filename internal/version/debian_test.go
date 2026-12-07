package version

import (
	"errors"
	"os/exec"
	"testing"
)

// debianOrders are pairs whose order dpkg --compare-versions decides; the
// tools update relies on that order before it installs.
var debianOrders = []struct {
	a, b string
	want int
}{
	{"4.145.0", "4.145.0", 0},
	{"4.145.0-rc.1", "4.145.0", 1}, // a Debian revision, not a prerelease
	{"1.2.3+9", "1.2.4", -1},
	{"1.2.3+9", "1.2.3", 1},
	{"2.0.50", "2.1.9", -1},
	{"2.10.0", "2.9.9", 1},
	{"1.0~rc1", "1.0", -1},
	{"1.0~rc1", "1.0~rc2", -1},
	{"1:1.0", "2.0", 1},
	{"0:1.0", "1.0", 0},
	{"1:130.0-1", "1:131.0-2", -1},
	{"156.0.8078.129-1~deb13u1", "156.0.8078.79-1~deb13u1", 1},
	{"2026.10.25", "2026.1.1", 1},
	{"1.0a", "1.0", 1},
	{"1.0.a", "1.0+", 1}, // "." orders after "+"
	{"1.007", "1.7", 0},
	{"1.0-1", "1.0-1.1", -1},
	{"18.35363.2", "18.19841.1", 1},
}

func TestCompareDebian(t *testing.T) {
	for _, test := range debianOrders {
		if got := CompareDebian(test.a, test.b); got != test.want {
			t.Errorf("%s vs %s: got %d, want %d", test.a, test.b, got, test.want)
		}
		if got := CompareDebian(test.b, test.a); got != -test.want {
			t.Errorf("%s vs %s: got %d, want %d", test.b, test.a, got, -test.want)
		}
	}
}

// TestCompareDebianMatchesDpkg asks dpkg itself where it is installed.
func TestCompareDebianMatchesDpkg(t *testing.T) {
	dpkg, err := exec.LookPath("dpkg")
	if err != nil {
		t.Skip("dpkg is not installed")
	}
	for _, test := range debianOrders {
		for op, want := range map[string]bool{"lt": test.want < 0, "eq": test.want == 0, "gt": test.want > 0} {
			err := exec.Command(dpkg, "--compare-versions", test.a, op, test.b).Run()
			var exit *exec.ExitError
			switch {
			case err == nil:
				if !want {
					t.Errorf("dpkg: %s %s %s holds", test.a, op, test.b)
				}
			case errors.As(err, &exit) && exit.ExitCode() == 1:
				if want {
					t.Errorf("dpkg: %s %s %s does not hold", test.a, op, test.b)
				}
			default:
				t.Fatalf("dpkg %s %s %s: %v", test.a, op, test.b, err)
			}
		}
	}
}
