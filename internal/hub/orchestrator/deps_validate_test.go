package orchestrator

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestNormalizeDependencyIDs(t *testing.T) {
	task := uuid.New()
	a, b := uuid.New(), uuid.New()
	got, err := NormalizeDependencyIDs(task, []uuid.UUID{b, a, b})
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if len(got) != 2 || got[0] == got[1] {
		t.Fatalf("dedupe failed: %v", got)
	}
	if got[0].String() > got[1].String() {
		t.Fatalf("ids not ascending: %v", got)
	}
	if _, err := NormalizeDependencyIDs(task, []uuid.UUID{task}); !errors.Is(err, ErrDependencySelf) {
		t.Fatalf("self edge: got %v", err)
	}
	if _, err := NormalizeDependencyIDs(task, []uuid.UUID{uuid.Nil}); !errors.Is(err, ErrDependencyInvalid) {
		t.Fatalf("nil edge: got %v", err)
	}
}

func TestValidateSubtaskSpecsRequiresBackwardDeps(t *testing.T) {
	if _, err := ValidateSubtaskSpecs(nil); !errors.Is(err, ErrSubtaskEmpty) {
		t.Fatalf("empty: %v", err)
	}
	if _, err := ValidateSubtaskSpecs([]SubtaskSpec{{Title: "a"}, {Title: "b", DependsOn: []int{0}}}); err != nil {
		t.Fatalf("valid specs rejected: %v", err)
	}
	if _, err := ValidateSubtaskSpecs([]SubtaskSpec{{Title: "a", DependsOn: []int{0}}}); !errors.Is(err, ErrSubtaskDependency) {
		t.Fatalf("self dependency: %v", err)
	}
	if _, err := ValidateSubtaskSpecs([]SubtaskSpec{{Title: "a"}, {Title: "b", DependsOn: []int{5}}}); !errors.Is(err, ErrSubtaskDependency) {
		t.Fatalf("forward dependency: %v", err)
	}
}

func TestComputeStartOverrideTokenBindsSnapshot(t *testing.T) {
	task, dep := uuid.New(), uuid.New()
	a := ComputeStartOverrideToken(task, []uuid.UUID{dep}, false, nil)
	b := ComputeStartOverrideToken(task, []uuid.UUID{dep}, false, nil)
	if a == "" || a != b {
		t.Fatalf("token not stable: %q %q", a, b)
	}
	if c := ComputeStartOverrideToken(task, nil, false, nil); c == a {
		t.Fatal("token did not change with empty deps")
	}
	if d := ComputeStartOverrideToken(task, []uuid.UUID{dep}, true, nil); d == a {
		t.Fatal("token did not change with archive")
	}
}

func TestClassifyDepsDBErrorMapsCycle(t *testing.T) {
	err := ClassifyDepsDBError(&pgconn.PgError{Code: "23514", Message: "cycle detected in task_dependencies"})
	if !errors.Is(err, ErrDependencyCycle) {
		t.Fatalf("cycle: got %v", err)
	}
	err = ClassifyDepsDBError(&pgconn.PgError{Code: "23503", Message: "fk violation"})
	if !errors.Is(err, ErrDependencyNotFound) {
		t.Fatalf("fk: got %v", err)
	}
}

func TestReviewPromptAndNoteNormalization(t *testing.T) {
	if _, err := NormalizeReviewNote("   "); !errors.Is(err, ErrReviewNoteRequired) {
		t.Fatalf("empty note: %v", err)
	}
	note, err := NormalizeReviewNote("  fix the failing test  ")
	if err != nil || note != "fix the failing test" {
		t.Fatalf("note = %q, %v", note, err)
	}
	prompt := BuildReviewRejectionPrompt(ReviewContext{TaskTitle: "T", ReviewNote: note, Instruction: "Do it."})
	if !strings.Contains(prompt, note) || !strings.Contains(prompt, "T") || !strings.Contains(prompt, "Do it.") {
		t.Fatalf("prompt missing fields: %q", prompt)
	}
}
