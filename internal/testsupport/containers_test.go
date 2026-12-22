package testsupport

import (
	"errors"
	"strings"
	"testing"
)

func withRequire(t *testing.T, v bool) {
	t.Helper()
	prev := requireContainers
	requireContainers = v
	t.Cleanup(func() { requireContainers = prev })
}

func TestCheckStartPassesErrorThroughWhenNotRequired(t *testing.T) {
	withRequire(t, false)
	want := errors.New("no docker")
	if got := checkStart("postgres", want); !errors.Is(got, want) {
		t.Fatalf("checkStart = %v, want %v", got, want)
	}
}

func TestCheckStartNilErrorNeverPanics(t *testing.T) {
	for _, req := range []bool{false, true} {
		withRequire(t, req)
		if err := checkStart("postgres", nil); err != nil {
			t.Fatalf("required=%v: checkStart(nil) = %v", req, err)
		}
	}
}

func TestCheckStartPanicsWhenRequired(t *testing.T) {
	withRequire(t, true)
	defer func() {
		r := recover()
		msg, _ := r.(string)
		if !strings.Contains(msg, "minio") || !strings.Contains(msg, "no docker") {
			t.Fatalf("panic = %v, want message naming minio and the cause", r)
		}
	}()
	_ = checkStart("minio", errors.New("no docker"))
	t.Fatal("checkStart returned instead of panicking")
}
