package main

import "testing"

func TestRunRejectsNonPositiveCount(t *testing.T) {
	if err := run([]string{"--count=0"}); err == nil {
		t.Fatal("run: expected error for count=0")
	}
}

func TestRunRejectsNegativeRamp(t *testing.T) {
	if err := run([]string{"--count=1", "--ramp=-1s"}); err == nil {
		t.Fatal("run: expected error for negative ramp")
	}
}
