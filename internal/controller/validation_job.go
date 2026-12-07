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
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/kraftr-tech/carton/api/v1alpha1"
	"github.com/kraftr-tech/carton/internal/validation"
)

const (
	// validationSkillLabel names the Skill a validation Job belongs to.
	validationSkillLabel = "mcp.kraftr.tech/skill"
	// Annotations recording what a validation Job checks.
	validationVersionAnnotation   = "mcp.kraftr.tech/version"
	validationImageAnnotation     = "mcp.kraftr.tech/image"
	validationValidatorAnnotation = "mcp.kraftr.tech/validator"

	validationContainerName = "validate"

	// Skill.status.versions[].reason values.
	reasonValidationRunning = "ValidationRunning"
	reasonValidationQueued  = "ValidationQueued"
	reasonImagePullFailed   = "ImagePullFailed"
	// reasonValidationNotScheduled: no validation pod could be created or
	// scheduled before the deadline (ResourceQuota, LimitRange, no node).
	reasonValidationNotScheduled = "ValidationNotScheduled"
	reasonValidationError        = "ValidationError"
	reasonLimitExceeded          = "LimitExceeded"
	// reasonInvalidSkill ("InvalidSkill") is shared with the catalog condition.

	maxStatusMessageBytes = 1024
)

// skillNameRE is the SEP-2640 frontmatter.name rule, re-checked on reports
// before a name is trusted for collision detection.
var skillNameRE = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// validationJobName returns a stable, DNS-safe Job name for one validation of
// (skill, version, image) by validator.
func validationJobName(skillName, version, image, validator string) string {
	sum := sha256.Sum256([]byte(version + "\x00" + image + "\x00" + validator))
	prefix := skillName
	if len(prefix) > 40 {
		prefix = strings.TrimRight(prefix[:40], "-.")
	}
	return prefix + "-validate-" + hex.EncodeToString(sum[:])[:10]
}

// buildValidationJob returns the Job validating one Skill version: a single
// carton-server validate container reading the version's OCI Image Volume and
// writing a validation.Report to its termination message.
func buildValidationJob(skill *v1alpha1.Skill, sv v1alpha1.SkillVersion, name, serverImage string) *batchv1.Job {
	labels := map[string]string{
		ManagedByLabel:       ManagedByValue,
		appNameLabel:         appNameValue,
		validationSkillLabel: skill.Name,
	}
	volName := VolumeNameForSkill(skill.Name)
	var pullSecrets []corev1.LocalObjectReference
	for _, ref := range skill.Spec.ImagePullSecrets {
		pullSecrets = append(pullSecrets, corev1.LocalObjectReference{Name: ref.Name})
	}

	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: skill.Namespace,
			Labels:    labels,
			Annotations: map[string]string{
				validationVersionAnnotation:   sv.Version,
				validationImageAnnotation:     sv.Image,
				validationValidatorAnnotation: serverImage,
			},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:            ptr.To(int32(2)),
			ActiveDeadlineSeconds:   ptr.To(int64(300)),
			TTLSecondsAfterFinished: ptr.To(int32(600)),
			// Evictions, preemptions and node loss say nothing about the
			// skill: retry without consuming the backoff limit.
			PodFailurePolicy: &batchv1.PodFailurePolicy{
				Rules: []batchv1.PodFailurePolicyRule{{
					Action: batchv1.PodFailurePolicyActionIgnore,
					OnPodConditions: []batchv1.PodFailurePolicyOnPodConditionsPattern{{
						Type:   corev1.DisruptionTarget,
						Status: corev1.ConditionTrue,
					}},
				}},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					RestartPolicy:                 corev1.RestartPolicyNever,
					AutomountServiceAccountToken:  ptr.To(false),
					TerminationGracePeriodSeconds: ptr.To(int64(5)),
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot: ptr.To(true),
						RunAsUser:    ptr.To(nonRootUID),
						RunAsGroup:   ptr.To(nonRootGID),
						SeccompProfile: &corev1.SeccompProfile{
							Type: corev1.SeccompProfileTypeRuntimeDefault,
						},
					},
					ImagePullSecrets: pullSecrets,
					Volumes: []corev1.Volume{{
						Name: volName,
						VolumeSource: corev1.VolumeSource{
							Image: &corev1.ImageVolumeSource{
								Reference:  sv.Image,
								PullPolicy: corev1.PullIfNotPresent,
							},
						},
					}},
					Containers: []corev1.Container{{
						Name:                     validationContainerName,
						Image:                    serverImage,
						Args:                     []string{"validate", "--skills-dir=/skills"},
						TerminationMessagePath:   corev1.TerminationMessagePathDefault,
						TerminationMessagePolicy: corev1.TerminationMessageReadFile,
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("50m"),
								corev1.ResourceMemory: resource.MustParse("64Mi"),
							},
							Limits: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("500m"),
								corev1.ResourceMemory: resource.MustParse("256Mi"),
							},
						},
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: ptr.To(false),
							ReadOnlyRootFilesystem:   ptr.To(true),
							Capabilities: &corev1.Capabilities{
								Drop: []corev1.Capability{"ALL"},
							},
						},
						VolumeMounts: []corev1.VolumeMount{{
							Name:      volName,
							MountPath: skillsMountPrefix + skill.Name,
							ReadOnly:  true,
						}},
					}},
				},
			},
		},
	}
}

// concludeValidation derives a validation result from a Job and its pods.
// done is false while the Job is still running; the returned Message then
// describes why (for example an image pull error). Version, Image, Validator
// and LastValidated are left for the caller.
func concludeValidation(job *batchv1.Job, pods []corev1.Pod) (v1alpha1.SkillVersionStatus, bool) {
	// A decodable report is final: validation is deterministic for a digest,
	// so retries of the same Job cannot change it.
	var lastTerminated *corev1.ContainerStateTerminated
	for i := range pods {
		cs := validateContainerStatus(&pods[i])
		if cs == nil || cs.State.Terminated == nil {
			continue
		}
		term := cs.State.Terminated
		if report, err := validation.Decode(term.Message); err == nil {
			return resultFromReport(report), true
		}
		if lastTerminated == nil || term.FinishedAt.After(lastTerminated.FinishedAt.Time) {
			lastTerminated = term
		}
	}

	if failed := jobCondition(job, batchv1.JobFailed); failed != nil {
		if failed.Reason == batchv1.JobReasonDeadlineExceeded && lastTerminated == nil {
			if msg, unscheduled := unscheduledMessage(pods); unscheduled {
				return invalid(reasonValidationNotScheduled, "validation pod was not scheduled before the deadline: "+msg), true
			}
			return invalid(reasonImagePullFailed,
				"validation pod did not start before the deadline: "+pendingMessage(pods, "the skill image could not be pulled")), true
		}
		msg := failed.Message
		if lastTerminated != nil {
			msg = fmt.Sprintf("validator exited with code %d (%s)", lastTerminated.ExitCode, lastTerminated.Reason)
		}
		return invalid(reasonValidationError, msg), true
	}
	if jobCondition(job, batchv1.JobComplete) != nil {
		return invalid(reasonValidationError, "validator completed without a readable report"), true
	}

	return v1alpha1.SkillVersionStatus{
		State:   SkillVersionPending,
		Reason:  reasonValidationRunning,
		Message: pendingMessage(pods, "validation Job "+job.Name+" is running"),
	}, false
}

func resultFromReport(report validation.Report) v1alpha1.SkillVersionStatus {
	switch {
	case report.Error != "":
		return invalid(reasonValidationError, report.Error)
	case report.QuarantinedCount > 0:
		reason, msg := reasonValidationError, "skill quarantined by the validator"
		if len(report.Quarantined) > 0 {
			q := report.Quarantined[0]
			switch q.Reason {
			case "invalid_skill":
				reason = reasonInvalidSkill
			case "limit_exceeded":
				reason = reasonLimitExceeded
			}
			if q.Detail != "" {
				msg = q.Detail
			}
		}
		return invalid(reason, msg)
	case report.Loaded == 0:
		return invalid(reasonInvalidSkill, "the image contains no skill")
	case report.Loaded > 1 || len(report.Skills) != 1:
		return invalid(reasonValidationError, fmt.Sprintf("validator reported %d skills, want 1", report.Loaded))
	}
	name := report.Skills[0].Name
	if len(name) > 64 || !skillNameRE.MatchString(name) {
		return invalid(reasonValidationError, fmt.Sprintf("validator reported an invalid skill name %q", name))
	}
	return v1alpha1.SkillVersionStatus{State: SkillVersionValidated, SkillName: name}
}

func invalid(reason, msg string) v1alpha1.SkillVersionStatus {
	return v1alpha1.SkillVersionStatus{
		State:   SkillVersionInvalid,
		Reason:  reason,
		Message: truncateMessage(msg),
	}
}

func validateContainerStatus(pod *corev1.Pod) *corev1.ContainerStatus {
	for i := range pod.Status.ContainerStatuses {
		if pod.Status.ContainerStatuses[i].Name == validationContainerName {
			return &pod.Status.ContainerStatuses[i]
		}
	}
	return nil
}

// pendingMessage describes why a validation pod has not finished, preferring
// a container waiting reason such as ErrImagePull.
func pendingMessage(pods []corev1.Pod, fallback string) string {
	for i := range pods {
		cs := validateContainerStatus(&pods[i])
		if cs == nil || cs.State.Waiting == nil {
			continue
		}
		w := cs.State.Waiting
		if w.Reason == "" || w.Reason == "ContainerCreating" || w.Reason == "PodInitializing" {
			continue
		}
		if w.Message != "" {
			return truncateMessage(w.Reason + ": " + w.Message)
		}
		return w.Reason
	}
	if msg, unscheduled := unscheduledMessage(pods); unscheduled && len(pods) > 0 {
		return msg
	}
	return fallback
}

// unscheduledMessage reports whether no validation pod reached a node: none
// was created (for example rejected by a ResourceQuota or LimitRange, see the
// Job's FailedCreate events) or none was scheduled.
func unscheduledMessage(pods []corev1.Pod) (string, bool) {
	if len(pods) == 0 {
		return "no validation pod was created (check the Job's FailedCreate events, ResourceQuota and LimitRange)", true
	}
	var msg string
	for i := range pods {
		p := &pods[i]
		if p.Spec.NodeName != "" || len(p.Status.ContainerStatuses) > 0 {
			return "", false
		}
		for _, c := range p.Status.Conditions {
			if c.Type != corev1.PodScheduled {
				continue
			}
			if c.Status == corev1.ConditionTrue {
				return "", false
			}
			if msg == "" {
				msg = truncateMessage(strings.TrimSpace(c.Reason + ": " + c.Message))
			}
		}
	}
	if msg == "" {
		msg = "validation pod is not bound to a node"
	}
	return msg, true
}

func jobCondition(job *batchv1.Job, t batchv1.JobConditionType) *batchv1.JobCondition {
	for i := range job.Status.Conditions {
		c := &job.Status.Conditions[i]
		if c.Type == t && c.Status == corev1.ConditionTrue {
			return c
		}
	}
	return nil
}

func truncateMessage(s string) string {
	if len(s) <= maxStatusMessageBytes {
		return s
	}
	cut := maxStatusMessageBytes - len("…")
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut] + "…"
}
