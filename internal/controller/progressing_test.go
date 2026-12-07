/*
Copyright 2026 Kraftr.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestBuildProgressingCondition(t *testing.T) {
	stalled := []appsv1.DeploymentCondition{{
		Type:   appsv1.DeploymentProgressing,
		Status: corev1.ConditionFalse,
		Reason: "ProgressDeadlineExceeded",
	}}

	tests := []struct {
		name       string
		generation int64
		status     appsv1.DeploymentStatus
		desired    int32
		awaiting   []ValidationDetail
		wantStatus metav1.ConditionStatus
		wantReason string
	}{
		{
			name:       "spec change not yet observed",
			generation: 3,
			status:     appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1},
			desired:    1,
			wantStatus: metav1.ConditionTrue,
			wantReason: reasonRolloutInProgress,
		},
		{
			// Surge pod created but not ready; old replica still serving.
			name:       "surge pod not ready",
			generation: 3,
			status:     appsv1.DeploymentStatus{ObservedGeneration: 3, Replicas: 2, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1},
			desired:    1,
			wantStatus: metav1.ConditionTrue,
			wantReason: reasonRolloutInProgress,
		},
		{
			name:       "rollout complete",
			generation: 3,
			status:     appsv1.DeploymentStatus{ObservedGeneration: 3, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1},
			desired:    1,
			wantStatus: metav1.ConditionFalse,
			wantReason: reasonRolloutComplete,
		},
		{
			name:       "scaled to zero",
			generation: 3,
			status:     appsv1.DeploymentStatus{ObservedGeneration: 3},
			desired:    0,
			wantStatus: metav1.ConditionFalse,
			wantReason: reasonRolloutComplete,
		},
		{
			name:       "rollout complete, validation pending",
			generation: 3,
			status:     appsv1.DeploymentStatus{ObservedGeneration: 3, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1},
			desired:    1,
			awaiting:   []ValidationDetail{{BindingName: "b", SkillName: "s", Version: "1.0.0"}},
			wantStatus: metav1.ConditionTrue,
			wantReason: reasonAwaitingValidation,
		},
		{
			name:       "progress deadline exceeded",
			generation: 3,
			status:     appsv1.DeploymentStatus{ObservedGeneration: 3, Replicas: 2, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1, Conditions: stalled},
			desired:    1,
			wantStatus: metav1.ConditionFalse,
			wantReason: reasonRolloutStalled,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deploy := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Name: "cat", Generation: tt.generation},
				Status:     tt.status,
			}
			got := buildProgressingCondition(7, deploy, tt.desired, tt.awaiting)
			if got.Type != ConditionProgressing || got.Status != tt.wantStatus || got.Reason != tt.wantReason {
				t.Fatalf("got %s=%s (%s), want %s (%s): %s", got.Type, got.Status, got.Reason, tt.wantStatus, tt.wantReason, got.Message)
			}
			if got.ObservedGeneration != 7 {
				t.Fatalf("observedGeneration = %d, want 7", got.ObservedGeneration)
			}
		})
	}
}
