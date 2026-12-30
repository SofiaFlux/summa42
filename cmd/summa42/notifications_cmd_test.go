package main

import (
	"bytes"
	"reflect"
	"testing"
)

func TestNotificationsSettleNeedsOneAnswer(t *testing.T) {
	api := &fakeControlAPI{}
	run := func(args ...string) error {
		command := newRootCommandWithClient(api)
		command.SetArgs(append([]string{"notifications", "settle"}, args...))
		command.SetOut(&bytes.Buffer{})
		command.SetErr(&bytes.Buffer{})
		return command.Execute()
	}
	for _, args := range [][]string{{"k"}, {"k", "--arrived", "--missing"}, {"--arrived"}} {
		if err := run(args...); err == nil {
			t.Errorf("%q: accepted", args)
		}
	}
	if err := run("approval:a", "--arrived"); err != nil {
		t.Fatal(err)
	}
	if err := run("approval:a", "--missing"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"approval:a true", "approval:a false"}; !reflect.DeepEqual(api.settled, want) {
		t.Fatalf("settled %q, want %q", api.settled, want)
	}
}
