/*
Copyright 2026 The Kubernetes Authors.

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

package actions

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

func TestUpgradeWorkloadManifests(t *testing.T) {
	client := fake.NewSimpleClientset()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	// A fake client does not automatically create Pods or controller status.
	// The action therefore cannot save a baseline for these objects.
	if err := createWorkloadSnapshot(ctx, client, "registry.k8s.io/pause:3.10"); err == nil {
		t.Fatal("saved a snapshot for workloads that were not running")
	}
	if _, err := client.CoreV1().Namespaces().Get(context.Background(), workloadNamespace, metav1.GetOptions{}); err != nil {
		t.Fatal(err)
	}
	for _, a := range client.Actions() {
		if a.GetVerb() == "create" && a.GetResource().Resource == "configmaps" {
			t.Fatal("tried to persist a baseline without ready Pods")
		}
	}
	for _, name := range []string{"replicationcontrollers", "replicasets", "deployments", "daemonsets", "statefulsets"} {
		count := 0
		for _, a := range client.Actions() {
			if a.GetVerb() == "create" && a.GetResource().Resource == name {
				count++
			}
		}
		if count != 1 {
			t.Errorf("%s: got %d creates, want one", name, count)
		}
	}
	d, err := client.AppsV1().Deployments(workloadNamespace).Get(context.Background(), "deployment", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c := d.Spec.Template.Spec.Containers[0]
	if c.Image != "registry.k8s.io/pause:3.10" || c.ImagePullPolicy != corev1.PullNever {
		t.Errorf("Deployment isn't using only the preloaded pause image: %+v", c)
	}
}

func TestCreateWorkloadRetry(t *testing.T) {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: workloadNamespace}}
	resource := schema.GroupResource{Resource: "namespaces"}
	t.Run("temporary error followed by a created object", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var attempts int
		create := func(context.Context, *corev1.Namespace, metav1.CreateOptions) (*corev1.Namespace, error) {
			attempts++
			if attempts == 1 {
				return nil, apierrors.NewTooManyRequests("try again", 0)
			}
			obj := ns.DeepCopy()
			obj.UID = "from-api"
			return obj, nil
		}
		obj, err := createWorkload(create, ns)(ctx)
		if err != nil || obj == nil || obj.GetUID() != "from-api" || attempts != 2 {
			t.Fatalf("create: attempts=%d, object=%v, error=%v", attempts, obj, err)
		}
	})
	t.Run("already exists is not retried or adopted", func(t *testing.T) {
		var attempts int
		create := func(context.Context, *corev1.Namespace, metav1.CreateOptions) (*corev1.Namespace, error) {
			attempts++
			return nil, apierrors.NewAlreadyExists(resource, ns.Name)
		}
		if _, err := createWorkload(create, ns)(context.Background()); !apierrors.IsAlreadyExists(err) || attempts != 1 {
			t.Fatalf("create: attempts=%d, error=%v", attempts, err)
		}
	})
	t.Run("parent deadline bounds retries", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		create := func(context.Context, *corev1.Namespace, metav1.CreateOptions) (*corev1.Namespace, error) {
			return nil, apierrors.NewTooManyRequests("still busy", 0)
		}
		if _, err := createWorkload(create, ns)(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("create: error=%v, want deadline exceeded", err)
		}
	})
}

func TestOriginalWorkloadPodContinuity(t *testing.T) {
	pod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{UID: "original"},
		Spec:       corev1.PodSpec{NodeName: "worker", Containers: []corev1.Container{{Name: "pause"}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning,
			Conditions:        []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			ContainerStatuses: []corev1.ContainerStatus{{Name: "pause"}},
		},
	}
	before, ready := readWorkloadPod(pod)
	if !ready {
		t.Fatal("healthy test pod is not ready")
	}
	for _, tc := range []struct {
		name      string
		change    func(*corev1.Pod)
		wantError bool
	}{
		{"unchanged", func(*corev1.Pod) {}, false},
		{"replaced", func(p *corev1.Pod) { p.UID = "replacement" }, true},
		{"restarted", func(p *corev1.Pod) { p.Status.ContainerStatuses[0].RestartCount++ }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := pod.DeepCopy()
			tc.change(current)
			after, ready := readWorkloadPod(*current)
			if !ready {
				t.Fatal("fixture is not ready")
			}
			// Having a second healthy replica does not excuse changing the original pod.
			err := checkOriginalWorkloadPods(map[types.UID]int32{pod.UID: before},
				map[types.UID]int32{current.UID: after, "scaled": before})
			if (err != nil) != tc.wantError {
				t.Fatalf("continuity error = %v, want error: %v", err, tc.wantError)
			}
		})
	}
	pod.Status.Conditions[0].Status = corev1.ConditionFalse
	if _, ready := readWorkloadPod(pod); ready {
		t.Fatal("unready test pod counted as ready")
	}
}

func TestVerifyWorkloadSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name               string
		replaceBeforeReady bool
		changeRevision     bool
	}{
		{name: "healthy"},
		{name: "replaced-before-baseline", replaceBeforeReady: true},
		{name: "revision-changed-during-scale-up", changeRevision: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			meta := func(kind string) metav1.ObjectMeta {
				return metav1.ObjectMeta{Name: kind, Namespace: workloadNamespace, UID: types.UID(kind), Generation: 1}
			}
			d := &appsv1.Deployment{ObjectMeta: meta("deployment"),
				Status: appsv1.DeploymentStatus{ObservedGeneration: 1, UpdatedReplicas: 1, AvailableReplicas: 1}}
			d.Annotations = map[string]string{"deployment.kubernetes.io/revision": "1"}
			makePod := func(kind, name string) *corev1.Pod {
				m := meta(name)
				m.Labels = map[string]string{workloadLabel: kind}
				return &corev1.Pod{ObjectMeta: m,
					Spec: corev1.PodSpec{NodeName: "worker", Containers: []corev1.Container{{Name: "pause"}}},
					Status: corev1.PodStatus{Phase: corev1.PodRunning,
						Conditions:        []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
						ContainerStatuses: []corev1.ContainerStatus{{Name: "pause"}}}}
			}
			const original = "deployment-original"
			client := fake.NewSimpleClientset(d,
				&corev1.ReplicationController{ObjectMeta: meta("rc"), Status: corev1.ReplicationControllerStatus{ObservedGeneration: 1, ReadyReplicas: 1}},
				&appsv1.ReplicaSet{ObjectMeta: meta("rs"), Status: appsv1.ReplicaSetStatus{ObservedGeneration: 1, ReadyReplicas: 1}},
				&appsv1.DaemonSet{ObjectMeta: meta("daemonset"), Status: appsv1.DaemonSetStatus{ObservedGeneration: 1, DesiredNumberScheduled: 1, UpdatedNumberScheduled: 1, NumberReady: 1}},
				&appsv1.StatefulSet{ObjectMeta: meta("statefulset"), Status: appsv1.StatefulSetStatus{ObservedGeneration: 1, ReadyReplicas: 1, CurrentRevision: "1", UpdateRevision: "1"}},
				makePod("rc", "rc-pod"), makePod("rs", "rs-pod"), makePod("daemonset", "daemonset-pod"),
				makePod("statefulset", "statefulset-pod"), makePod("deployment", original),
			)
			// Model the API returning the controller it created. The fixture
			// already holds the objects and Pods that the ready check will read.
			client.PrependReactor("create", "*", func(a ktesting.Action) (bool, runtime.Object, error) {
				request := a.(ktesting.CreateAction).GetObject().(metav1.Object)
				result, err := client.Tracker().Get(a.GetResource(), a.GetNamespace(), request.GetName())
				if apierrors.IsNotFound(err) {
					// The Namespace, Service and snapshot ConfigMap are created normally.
					return false, nil, nil
				}
				if deployment, ok := result.(*appsv1.Deployment); ok && tc.replaceBeforeReady {
					deployment = deployment.DeepCopy()
					deployment.UID = "before-replacement"
					result = deployment
				}
				return true, result, err
			})
			err := createWorkloadSnapshot(ctx, client, "registry.k8s.io/pause:3.10")
			if tc.replaceBeforeReady {
				if err == nil || !strings.Contains(err.Error(), "test workload deployment was replaced") {
					t.Fatalf("create: want replacement mismatch, got %v", err)
				}
				if _, err := client.CoreV1().ConfigMaps(workloadNamespace).Get(ctx, workloadSnapshotName, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
					t.Fatalf("expected no persisted snapshot after replacement, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			cm, err := client.CoreV1().ConfigMaps(workloadNamespace).Get(ctx, workloadSnapshotName, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			var snapshot workloadSnapshot
			if err := json.Unmarshal([]byte(cm.Data["snapshot"]), &snapshot); err != nil {
				t.Fatal(err)
			}
			if snapshot.Objects["deployment"].UID != d.UID || len(snapshot.Pods) != len(workloadKinds) {
				t.Fatalf("unexpected persisted snapshot: %+v", snapshot)
			}
			reads := 0
			client.PrependReactor("get", "configmaps", func(ktesting.Action) (bool, runtime.Object, error) {
				reads++
				if reads == 1 {
					return true, nil, &url.Error{Op: "Get", Err: io.EOF}
				}
				return false, nil, nil
			})
			client.PrependReactor("get", "deployments", func(a ktesting.Action) (bool, runtime.Object, error) {
				if a.GetSubresource() != "scale" {
					return false, nil, nil
				}
				return true, &autoscalingv1.Scale{ObjectMeta: metav1.ObjectMeta{Name: d.Name}}, nil
			})
			var scales []int32
			// Model the controller adding the second Pod after the scale update.
			client.PrependReactor("update", "deployments", func(a ktesting.Action) (bool, runtime.Object, error) {
				if a.GetSubresource() != "scale" {
					return false, nil, nil
				}
				scale := a.(ktesting.UpdateAction).GetObject().(*autoscalingv1.Scale)
				n := scale.Spec.Replicas
				scales = append(scales, n)
				d.Generation++
				d.Status = appsv1.DeploymentStatus{ObservedGeneration: d.Generation, UpdatedReplicas: n, AvailableReplicas: n}
				dvr := appsv1.SchemeGroupVersion.WithResource("deployments")
				pvr := corev1.SchemeGroupVersion.WithResource("pods")
				if n != 2 {
					t.Fatalf("unexpected scale request: %d replicas", n)
				}
				if tc.changeRevision {
					d.Annotations["deployment.kubernetes.io/revision"] = "2"
				}
				if err := client.Tracker().Create(pvr, makePod("deployment", "deployment-scaled"), workloadNamespace); err != nil {
					return true, nil, err
				}
				return true, scale, client.Tracker().Update(dvr, d, workloadNamespace)
			})
			err = verifyWorkloadSnapshot(ctx, client)
			if reads != 2 {
				t.Errorf("baseline reads = %d, want 2", reads)
			}
			if tc.changeRevision {
				if err == nil || !strings.Contains(err.Error(), "scale-up changed workload") || !slices.Equal(scales, []int32{2}) {
					t.Fatalf("expected revision mismatch at scale-up; scales=%v error=%v", scales, err)
				}
			} else if err != nil || !slices.Equal(scales, []int32{2}) {
				t.Fatalf("scale-up failed; scales=%v error=%v", scales, err)
			}
		})
	}
}
