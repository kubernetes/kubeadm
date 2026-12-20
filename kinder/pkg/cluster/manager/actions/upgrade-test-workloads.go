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
	_ "embed" // Embed the test workload manifests in the Kinder binary.
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/yaml"

	"k8s.io/kubeadm/kinder/pkg/cluster/status"
)

const (
	workloadNamespace    = "kinder-upgrade-workloads"
	workloadSnapshotName = "original-workloads"
	workloadLabel        = "kinder-upgrade-workload"
)

var workloadKinds = [...]string{"rc", "rs", "deployment", "daemonset", "statefulset"}

//go:embed assets/upgrade-workloads.yaml
var upgradeWorkloadManifests string

type workloadObjectState struct {
	UID        types.UID
	Generation int64
	Revision   string
}

type workloadSnapshot struct {
	Objects map[string]workloadObjectState
	Pods    map[types.UID]int32
}

func createTestWorkloads(c *status.Cluster, timeout time.Duration) error {
	client, err := workloadClient(c)
	if err != nil {
		return err
	}
	image, err := preloadedPauseImage(c)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return createWorkloadSnapshot(ctx, client, image)
}

func verifyTestWorkloads(c *status.Cluster, timeout time.Duration) error {
	client, err := workloadClient(c)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return verifyWorkloadSnapshot(ctx, client)
}

func workloadClient(c *status.Cluster) (kubernetes.Interface, error) {
	cfg, err := clientcmd.BuildConfigFromFlags("", c.KubeConfigPath())
	if err != nil {
		return nil, fmt.Errorf("load Kinder kubeconfig: %w", err)
	}
	return kubernetes.NewForConfig(cfg)
}

func preloadedPauseImage(c *status.Cluster) (string, error) {
	n := c.BootstrapControlPlane()
	if n == nil {
		return "", fmt.Errorf("cluster has no bootstrap control-plane node")
	}
	// The node-image builder preloads the same images reported by kubeadm.
	version, err := n.Command("kubeadm", "version", "-o", "short").Silent().RunAndCapture()
	if err != nil || len(version) != 1 {
		return "", fmt.Errorf("cannot determine the installed kubeadm version: output=%v error=%v", version, err)
	}
	images, err := n.Command("kubeadm", "config", "images", "list", "--kubernetes-version="+strings.TrimSpace(version[0])).Silent().RunAndCapture()
	if err != nil {
		return "", fmt.Errorf("list preloaded kubeadm images: %w", err)
	}
	for _, image := range images {
		image = strings.TrimSpace(image)
		if strings.Contains(image, "/pause:") {
			return image, nil
		}
	}
	return "", fmt.Errorf("kubeadm did not list a pause image")
}

func createWorkloadSnapshot(ctx context.Context, client kubernetes.Interface, pauseImage string) error {
	var objects struct {
		Namespace   corev1.Namespace             `json:"namespace"`
		Service     corev1.Service               `json:"service"`
		RC          corev1.ReplicationController `json:"rc"`
		RS          appsv1.ReplicaSet            `json:"rs"`
		Deployment  appsv1.Deployment            `json:"deployment"`
		DaemonSet   appsv1.DaemonSet             `json:"daemonset"`
		StatefulSet appsv1.StatefulSet           `json:"statefulset"`
	}
	manifest := strings.ReplaceAll(upgradeWorkloadManifests, "PAUSE_IMAGE", pauseImage)
	if err := yaml.UnmarshalStrict([]byte(manifest), &objects); err != nil {
		return fmt.Errorf("decode test workload manifests: %w", err)
	}

	core, apps := client.CoreV1(), client.AppsV1()
	// Create the Namespace and headless Service before the five controllers.
	if _, err := createWorkload(core.Namespaces().Create, &objects.Namespace)(ctx); err != nil {
		return err
	}
	if _, err := createWorkload(core.Services(workloadNamespace).Create, &objects.Service)(ctx); err != nil {
		return err
	}
	creations := []func(context.Context) (metav1.Object, error){
		createWorkload(core.ReplicationControllers(workloadNamespace).Create, &objects.RC),
		createWorkload(apps.ReplicaSets(workloadNamespace).Create, &objects.RS),
		createWorkload(apps.Deployments(workloadNamespace).Create, &objects.Deployment),
		createWorkload(apps.DaemonSets(workloadNamespace).Create, &objects.DaemonSet),
		createWorkload(apps.StatefulSets(workloadNamespace).Create, &objects.StatefulSet),
	}
	created := make(map[string]types.UID, len(creations))
	for _, create := range creations {
		obj, err := create(ctx)
		if err != nil {
			return err
		}
		created[obj.GetName()] = obj.GetUID()
	}

	snapshot, err := waitForWorkloadSnapshot(ctx, client, 1)
	if err != nil {
		return err
	}
	for name, state := range snapshot.Objects {
		if state.UID != created[name] {
			return fmt.Errorf("test workload %s was replaced before the baseline was recorded", name)
		}
	}
	data, err := json.Marshal(snapshot)
	if err != nil {
		return err
	}
	_, err = createWorkload(core.ConfigMaps(workloadNamespace).Create, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: workloadSnapshotName},
		Data:       map[string]string{"snapshot": string(data)},
	})(ctx)
	return err
}

func createWorkload[T metav1.Object](create func(context.Context, T, metav1.CreateOptions) (T, error), obj T) func(context.Context) (metav1.Object, error) {
	return func(ctx context.Context) (metav1.Object, error) {
		// Never adopt an existing object if a retried create reports AlreadyExists.
		created, err := retryWorkloadAPI(ctx, retryWorkloadRead, func(ctx context.Context) (T, error) {
			return create(ctx, obj, metav1.CreateOptions{})
		})
		if err != nil {
			return nil, fmt.Errorf("create test %T %s: %w", obj, obj.GetName(), err)
		}
		return created, nil
	}
}

func verifyWorkloadSnapshot(ctx context.Context, client kubernetes.Interface) error {
	cm, err := retryWorkloadAPI(ctx, retryWorkloadRead, func(ctx context.Context) (*corev1.ConfigMap, error) {
		return client.CoreV1().ConfigMaps(workloadNamespace).Get(ctx, workloadSnapshotName, metav1.GetOptions{})
	})
	if err != nil {
		return fmt.Errorf("read original test workloads: %w", err)
	}
	var original workloadSnapshot
	if err := json.Unmarshal([]byte(cm.Data["snapshot"]), &original); err != nil {
		return fmt.Errorf("decode original test workloads: %w", err)
	}
	if len(original.Objects) != len(workloadKinds) || len(original.Pods) < len(workloadKinds) {
		return fmt.Errorf("original test workload snapshot is incomplete")
	}

	current, err := waitForWorkloadSnapshot(ctx, client, 1)
	if err != nil {
		return err
	}
	if !maps.Equal(original.Objects, current.Objects) {
		return fmt.Errorf("workload identity or revision changed: before=%+v after=%+v", original.Objects, current.Objects)
	}
	if len(original.Pods) != len(current.Pods) {
		return fmt.Errorf("workload pod count changed: before=%d after=%d", len(original.Pods), len(current.Pods))
	}
	if err := checkOriginalWorkloadPods(original.Pods, current.Pods); err != nil {
		return err
	}

	if err := scaleTestDeployment(ctx, client, 2); err != nil {
		return err
	}
	scaled, err := waitForWorkloadSnapshot(ctx, client, 2)
	if err != nil {
		return err
	}
	// Scaling changes the Deployment generation, but not its rollout revision.
	expected := maps.Clone(original.Objects)
	deployment := expected["deployment"]
	deployment.Generation = scaled.Objects["deployment"].Generation
	expected["deployment"] = deployment
	if !maps.Equal(expected, scaled.Objects) {
		return fmt.Errorf("scale-up changed workload identity or rollout revision: before=%+v after=%+v", expected, scaled.Objects)
	}
	if err := checkOriginalWorkloadPods(original.Pods, scaled.Pods); err != nil {
		return fmt.Errorf("scale-up disturbed an original pod: %w", err)
	}

	return nil
}

func scaleTestDeployment(ctx context.Context, client kubernetes.Interface, replicas int32) error {
	deployments := client.AppsV1().Deployments(workloadNamespace)
	_, err := retryWorkloadAPI(ctx, func(err error) bool {
		return apierrors.IsConflict(err) || retryWorkloadRead(err)
	}, func(ctx context.Context) (*autoscalingv1.Scale, error) {
		scale, err := deployments.GetScale(ctx, "deployment", metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		scale.Spec.Replicas = replicas
		return deployments.UpdateScale(ctx, "deployment", scale, metav1.UpdateOptions{})
	})
	if err != nil {
		return fmt.Errorf("scale test Deployment to %d replicas: %w", replicas, err)
	}
	return nil
}

func waitForWorkloadSnapshot(ctx context.Context, client kubernetes.Interface, replicas int32) (*workloadSnapshot, error) {
	var snapshot *workloadSnapshot
	err := wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		var err error
		snapshot, err = retryWorkloadAPI(ctx, retryWorkloadRead, func(ctx context.Context) (*workloadSnapshot, error) {
			return readWorkloadSnapshot(ctx, client, replicas)
		})
		return snapshot != nil, err
	})
	if err != nil {
		return nil, fmt.Errorf("wait for test workloads with %d Deployment replicas: %w", replicas, err)
	}
	return snapshot, nil
}

// retryWorkloadAPI caps retries for temporary API/transport errors separately from
// the time allowed for controllers to reconcile the ready workloads.
func retryWorkloadAPI[T any](ctx context.Context, retryable func(error) bool, call func(context.Context) (T, error)) (T, error) {
	var result T
	var lastErr error
	err := wait.PollUntilContextTimeout(ctx, time.Second, 10*time.Second, true, func(ctx context.Context) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		result, lastErr = call(ctx)
		if lastErr != nil && retryable(lastErr) {
			return false, nil
		}
		return lastErr == nil, lastErr
	})
	if err != nil && lastErr != nil && retryable(lastErr) {
		return result, fmt.Errorf("%w (last API error: %v)", err, lastErr)
	}
	return result, err
}

func retryWorkloadRead(err error) bool {
	return apierrors.IsTimeout(err) || apierrors.IsServerTimeout(err) || apierrors.IsTooManyRequests(err) ||
		apierrors.IsServiceUnavailable(err) || apierrors.IsInternalError(err) ||
		utilnet.IsTimeout(err) || utilnet.IsProbableEOF(err) || utilnet.IsConnectionReset(err) ||
		utilnet.IsConnectionRefused(err) || utilnet.IsHTTP2ConnectionLost(err)
}

func readWorkloadSnapshot(ctx context.Context, client kubernetes.Interface, replicas int32) (*workloadSnapshot, error) {
	core := client.CoreV1()
	apps := client.AppsV1()
	get := metav1.GetOptions{}
	rc, err := core.ReplicationControllers(workloadNamespace).Get(ctx, "rc", get)
	if err != nil {
		return nil, err
	}
	rs, err := apps.ReplicaSets(workloadNamespace).Get(ctx, "rs", get)
	if err != nil {
		return nil, err
	}
	d, err := apps.Deployments(workloadNamespace).Get(ctx, "deployment", get)
	if err != nil {
		return nil, err
	}
	ds, err := apps.DaemonSets(workloadNamespace).Get(ctx, "daemonset", get)
	if err != nil {
		return nil, err
	}
	sts, err := apps.StatefulSets(workloadNamespace).Get(ctx, "statefulset", get)
	if err != nil {
		return nil, err
	}

	revision := d.Annotations["deployment.kubernetes.io/revision"]
	if rc.Status.ObservedGeneration < rc.Generation || rc.Status.ReadyReplicas != 1 ||
		rs.Status.ObservedGeneration < rs.Generation || rs.Status.ReadyReplicas != 1 ||
		d.Status.ObservedGeneration < d.Generation || d.Status.UpdatedReplicas != replicas || d.Status.AvailableReplicas != replicas || revision == "" ||
		ds.Status.ObservedGeneration < ds.Generation || ds.Status.DesiredNumberScheduled == 0 ||
		ds.Status.UpdatedNumberScheduled != ds.Status.DesiredNumberScheduled || ds.Status.NumberReady != ds.Status.DesiredNumberScheduled ||
		sts.Status.ObservedGeneration < sts.Generation || sts.Status.ReadyReplicas != 1 ||
		sts.Status.CurrentRevision == "" || sts.Status.CurrentRevision != sts.Status.UpdateRevision {
		return nil, nil
	}
	snapshot := &workloadSnapshot{
		Objects: map[string]workloadObjectState{
			"rc":          {rc.UID, rc.Generation, ""},
			"rs":          {rs.UID, rs.Generation, ""},
			"deployment":  {d.UID, d.Generation, revision},
			"daemonset":   {ds.UID, ds.Generation, ""},
			"statefulset": {sts.UID, sts.Generation, sts.Status.CurrentRevision},
		},
		Pods: make(map[types.UID]int32),
	}
	pods, err := core.Pods(workloadNamespace).List(ctx, metav1.ListOptions{LabelSelector: workloadLabel})
	if err != nil {
		return nil, err
	}
	counts := map[string]int32{}
	for _, pod := range pods.Items {
		kind := pod.Labels[workloadLabel]
		if _, ok := snapshot.Objects[kind]; !ok {
			return nil, fmt.Errorf("unexpected test pod %s with workload %q", pod.Name, kind)
		}
		restarts, ready := readWorkloadPod(pod)
		if !ready {
			return nil, nil
		}
		snapshot.Pods[pod.UID] = restarts
		counts[kind]++
	}
	for kind, expected := range map[string]int32{"rc": 1, "rs": 1, "deployment": replicas, "daemonset": ds.Status.DesiredNumberScheduled, "statefulset": 1} {
		if counts[kind] != expected {
			return nil, nil
		}
	}
	return snapshot, nil
}

func readWorkloadPod(pod corev1.Pod) (int32, bool) {
	// The embedded workloads each run one pause container and no init containers.
	if pod.UID == "" || pod.DeletionTimestamp != nil || pod.Status.Phase != corev1.PodRunning ||
		len(pod.Spec.Containers) != 1 || len(pod.Spec.InitContainers) != 0 ||
		len(pod.Status.ContainerStatuses) != 1 {
		return 0, false
	}
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
			return pod.Status.ContainerStatuses[0].RestartCount, true
		}
	}
	return 0, false
}

func checkOriginalWorkloadPods(original, current map[types.UID]int32) error {
	for uid, before := range original {
		after, ok := current[uid]
		if !ok {
			return fmt.Errorf("original test pod %s was replaced or removed", uid)
		}
		if before != after {
			return fmt.Errorf("original test pod %s restart count changed: before=%d after=%d", uid, before, after)
		}
	}
	return nil
}
