package main

import "testing"

func TestStringListFlag(t *testing.T) {
	var list stringList

	if got := list.String(); got != "" {
		t.Fatalf("String() = %q, want empty", got)
	}
	if err := list.Set("alpha"); err != nil {
		t.Fatalf("Set() error = %v", err)
	}
	if err := list.Set("beta"); err != nil {
		t.Fatalf("Set() error = %v", err)
	}
	if got := list.String(); got != "alpha,beta" {
		t.Fatalf("String() = %q, want alpha,beta", got)
	}
}
