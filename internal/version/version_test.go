package version

import "testing"

func TestString(t *testing.T) {
	oldVersion, oldCommit, oldDate := Version, Commit, Date
	t.Cleanup(func() {
		Version, Commit, Date = oldVersion, oldCommit, oldDate
	})
	Commit = "abc1234"
	Date = "2026-12-03T10:00:00Z"

	tests := []struct {
		name    string
		version string
		want    string
	}{
		{"unstamped build", "dev", "dev (commit abc1234, built 2026-12-03T10:00:00Z)"},
		{"release build", "v1.2.3", "v1.2.3 (commit abc1234, built 2026-12-03T10:00:00Z)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			Version = tt.version
			if got := String(); got != tt.want {
				t.Fatalf("String() = %q, want %q", got, tt.want)
			}
		})
	}
}
