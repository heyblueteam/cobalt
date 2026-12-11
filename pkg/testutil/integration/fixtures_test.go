//go:build integration

package integration

import (
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestCreateGitFixtureIsDeterministic(t *testing.T) {
	firstRoot := t.TempDir()
	secondRoot := t.TempDir()
	first, err := CreateGitFixture(context.Background(), firstRoot)
	if err != nil {
		t.Fatalf("first fixture: %v", err)
	}
	second, err := CreateGitFixture(context.Background(), secondRoot)
	if err != nil {
		t.Fatalf("second fixture: %v", err)
	}

	first.BarePath = ""
	second.BarePath = ""
	if !reflect.DeepEqual(first, second) {
		t.Fatalf("fixture commit graph changed across materializations:\nfirst:  %+v\nsecond: %+v", first, second)
	}
	for tag, want := range map[string]string{
		"A": first.CommitA, "B": first.CommitB, "C": first.CommitC, "unready": first.Unready,
		"static-A": first.StaticA, "static-broken": first.StaticBroken, "static-B": first.StaticB,
		"generator-A": first.GeneratorA, "generator-broken": first.GeneratorBroken, "generator-B": first.GeneratorB,
	} {
		got, err := gitOutput(context.Background(), "", nil, "--git-dir", filepath.Join(firstRoot, "git", "router-app.git"), "rev-parse", tag)
		if err != nil {
			t.Fatalf("fixture tag %s: %v", tag, err)
		}
		if strings.TrimSpace(got) != want {
			t.Fatalf("fixture tag %s = %q, want %q", tag, strings.TrimSpace(got), want)
		}
	}
}
