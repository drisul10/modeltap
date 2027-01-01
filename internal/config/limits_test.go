package config

import "testing"

// FR-015.4: a very large retention time would delete every row, because its date is out of range.
func TestFR015_RetentionLimit(t *testing.T) {
	for days, ok := range map[int]bool{0: false, 1: true, 90: true, 36500: true, 36501: false, 200000: false} {
		c := Default()
		c.Log.RetentionDays = days
		if err := c.Check(); (err == nil) != ok {
			t.Errorf("%d days: %v", days, err)
		}
	}
}

// withAgy makes the config treat this system as one that can run agy.
func withAgy(t *testing.T) {
	old := system
	system = "linux"
	t.Cleanup(func() { system = old })
}

// FR-047.7: agy is off on Windows.
func TestFR047_7_NoAgyOnWindows(t *testing.T) {
	defer func(s string) { system = s }(system)
	c := Default()
	c.AgyHome = t.TempDir()
	for name, want := range map[string]bool{"darwin": true, "linux": true, "windows": false} {
		system = name
		if c.HasBackend(BackendAgy) != want || Runs(BackendAgy) != want || !Runs(BackendCodex) {
			t.Errorf("%s: %v", name, c.HasBackend(BackendAgy))
		}
	}
}
