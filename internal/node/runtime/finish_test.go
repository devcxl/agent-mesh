package runtime

import (
	"context"
	"testing"
)

func TestFinish_WithoutHeldLeaseOmitsToken(t *testing.T) {
	lease := &fakeLease{token: 7, held: false}
	control := &fakeControl{}
	cfg := baseConfig(t, &fakeHistory{snap: &SessionSnapshot{}}, &fakeLLM{}, &fakeSink{}, lease, nil, nil)
	cfg.Control = control
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if _, err := eng.Finish(context.Background(), "completed", "done"); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	if control.reqs[0].ExpectedFencingToken != nil {
		t.Fatalf("expected no fencing token, got %v", control.reqs[0].ExpectedFencingToken)
	}
}
