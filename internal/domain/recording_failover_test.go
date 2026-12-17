package domain

import (
	"testing"
	"time"
)

func TestShouldCutMicroFragmentDynamic1To5Seconds(t *testing.T) {
	cfg := DefaultBulkSegmentConfig()

	// Under 1s: never cut, even if an IDR arrives.
	if ShouldCutMicroFragment(600*time.Millisecond, true, cfg) {
		t.Fatal("should not cut micro-fragment before 1s minimum window")
	}

	// Between 1s and 5s: cut only on IDR keyframe.
	if ShouldCutMicroFragment(2*time.Second, false, cfg) {
		t.Fatal("should wait for IDR keyframe between 1s and 5s")
	}
	if !ShouldCutMicroFragment(2*time.Second, true, cfg) {
		t.Fatal("expected micro-fragment cut on IDR at 2s")
	}

	// At 5s ceiling: force cut even without IDR (long-GOP fallback).
	if !ShouldCutMicroFragment(5*time.Second, false, cfg) {
		t.Fatal("expected forced micro-fragment cut at 5s max window")
	}
}

func TestBuildCloudObjectKeyHierarchy(t *testing.T) {
	ts := time.Date(2026, 12, 17, 15, 42, 9, 0, time.UTC)
	key := BuildCloudObjectKey("tenant_alpha", "cam_entrance_01", "continuous", ts, 15)
	expected := "tenant_alpha/cam_entrance_01/continuous/2026/12/17/20261217_154209_15s.mp4"
	if key != expected {
		t.Fatalf("expected %q, got %q", expected, key)
	}
}
