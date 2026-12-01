package database

import "testing"

func TestToDBString(t *testing.T) {
	cases := []struct {
		status VideoStatus
		want   string
	}{
		{StatusPending, "PROCESSING"},
		{StatusProcessing, "PROCESSING"},
		{StatusCompleted, "ACTIVE"},
		{StatusFailed, "FAILED"},
		{StatusUnknown, "PROCESSING"},
	}

	for _, tc := range cases {
		if got := tc.status.toDBString(); got != tc.want {
			t.Errorf("status %d toDBString() = %q, want %q", tc.status, got, tc.want)
		}
	}
}

func TestParseDBStatus(t *testing.T) {
	cases := []struct {
		raw  string
		want VideoStatus
	}{
		{"PROCESSING", StatusProcessing},
		{"pending", StatusProcessing},
		{"ACTIVE", StatusCompleted},
		{"completed", StatusCompleted},
		{"UNDER_REVIEW", StatusFailed},
		{"BLOCKED", StatusFailed},
		{"DELETED", StatusFailed},
		{"FAILED", StatusFailed},
		{"", StatusUnknown},
		{"other", StatusUnknown},
	}

	for _, tc := range cases {
		if got := parseDBStatus(tc.raw); got != tc.want {
			t.Errorf("parseDBStatus(%q) = %d, want %d", tc.raw, got, tc.want)
		}
	}
}

func TestNormalizeVideoUUID(t *testing.T) {
	cases := []struct {
		input string
		want  string
	}{
		{"123e4567-e89b-12d3-a456-426614174000.mp4", "123e4567-e89b-12d3-a456-426614174000"},
		{"123e4567-e89b-12d3-a456-426614174000.mov", "123e4567-e89b-12d3-a456-426614174000"},
		{" 123e4567-e89b-12d3-a456-426614174000 ", "123e4567-e89b-12d3-a456-426614174000"},
		{"abc", "abc"},
	}

	for _, tc := range cases {
		if got := normalizeVideoUUID(tc.input); got != tc.want {
			t.Errorf("normalizeVideoUUID(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}
