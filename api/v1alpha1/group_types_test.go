package v1alpha1

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestGroupUpdateValidationFailed(t *testing.T) {
	group := &Group{}
	group.UpdateStatusWithErrMessage(`spec.group_name must start with "aif-"`)

	if len(group.Status.Conditions) != 1 {
		t.Fatalf("expected 1 condition, got %d", len(group.Status.Conditions))
	}

	condition := group.Status.Conditions[0]
	if condition.Type != GroupReadyCondition {
		t.Fatalf("expected type %q, got %q", GroupReadyCondition, condition.Type)
	}
	if condition.Status != metav1.ConditionFalse {
		t.Fatalf("expected status False, got %q", condition.Status)
	}
	if condition.Reason != ReconcileFailed {
		t.Fatalf("expected reason %q, got %q", ReconcileFailed, condition.Reason)
	}
	if condition.Message != `spec.group_name must start with "aif-"` {
		t.Fatalf("unexpected message: %q", condition.Message)
	}
}

// TestGroupSpecApproversDeepCopy verifies that approver values are preserved
// and independently stored when a Group is deep copied.
func TestGroupSpecApproversDeepCopy(t *testing.T) {
	group := &Group{
		Spec: GroupSpec{
			Approvers: []string{"testapprover1", "testapprover2"},
		},
	}

	copiedGroup := group.DeepCopy()
	if len(copiedGroup.Spec.Approvers) != 2 || copiedGroup.Spec.Approvers[0] != "testapprover1" || copiedGroup.Spec.Approvers[1] != "testapprover2" {
		t.Fatalf("unexpected approvers in copied group: %#v", copiedGroup.Spec.Approvers)
	}

	group.Spec.Approvers[0] = "changed"
	if copiedGroup.Spec.Approvers[0] != "testapprover1" {
		t.Fatalf("expected copied approvers to be independent, got %#v", copiedGroup.Spec.Approvers)
	}
}
