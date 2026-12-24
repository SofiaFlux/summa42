package ghtriage

import (
	"errors"
	"testing"
)

func TestApiModeNeverFallsBackToPush(t *testing.T) {
	sizeErr := errors.New("export exceeds 256 KiB")
	otherErr := errors.New("publication supports unsigned ordinary single-parent commits only")
	cases := []struct {
		name       string
		mode       string
		greenfield bool
		exportErr  error
		oversized  bool
		wantPush   bool
		wantErr    bool
	}{
		{"api size limit", "api", false, sizeErr, true, false, true},
		{"api other error", "api", false, otherErr, false, false, true},
		{"api export ok", "api", false, nil, false, false, false},
		{"unset size limit", "", false, sizeErr, true, false, true},
		{"unset other error", "", false, otherErr, false, false, true},
		{"unset export ok", "", false, nil, false, false, false},
		{"unknown mode size limit", "carrier-pigeon", false, sizeErr, true, false, true},
		{"auto size limit", "auto", false, sizeErr, true, true, false},
		{"auto other error", "auto", false, otherErr, false, false, true},
		{"auto oversized but export ok", "auto", false, nil, true, false, false},
		{"git_push export ok", "git_push", false, nil, false, true, false},
		{"git_push size limit", "git_push", false, sizeErr, true, true, false},
		{"greenfield api export ok", "api", true, nil, false, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			push, err := publishRoute(tc.mode, tc.greenfield, tc.exportErr, tc.oversized)
			if push != tc.wantPush {
				t.Fatalf("publishRoute(%q, %v, %v, %v) push = %v, want %v", tc.mode, tc.greenfield, tc.exportErr, tc.oversized, push, tc.wantPush)
			}
			if tc.wantErr && err == nil {
				t.Fatalf("publishRoute(%q, %v, %v, %v) err = nil, want refusal", tc.mode, tc.greenfield, tc.exportErr, tc.oversized)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("publishRoute(%q, %v, %v, %v) err = %v, want nil", tc.mode, tc.greenfield, tc.exportErr, tc.oversized, err)
			}
			if tc.wantErr && tc.exportErr != nil && !errors.Is(err, tc.exportErr) {
				t.Fatalf("refusal %v does not wrap export error %v", err, tc.exportErr)
			}
		})
	}
}
