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
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"reflect"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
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

type workloadPodState struct {
	Node     string
	Revision string
	Restarts map[string]int32
}

type workloadObjectState struct {
	UID        types.UID
	Generation int64
	Revision   string
}

type workloadSnapshot struct {
	Objects map[string]workloadObjectState
	Pods    map[types.UID]workloadPodState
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
	decoder := yaml.NewYAMLOrJSONDecoder(strings.NewReader(strings.ReplaceAll(upgradeWorkloadManifests, "PAUSE_IMAGE", pauseImage)), 4096)
	for {
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err == io.EOF {
			break
		} else if err != nil {
			return fmt.Errorf("decode test workload manifest: %w", err)
		}
		obj, _, err := scheme.Codecs.UniversalDeserializer().Decode(raw, nil, nil)
		if err != nil {
			return fmt.Errorf("decode typed test workload: %w", err)
		}
		switch o := obj.(type) {
		case *corev1.Namespace:
			_, err = client.CoreV1().Namespaces().Create(ctx, o, metav1.CreateOptions{})
		case *corev1.Service:
			_, err = client.CoreV1().Services(workloadNamespace).Create(ctx, o, metav1.CreateOptions{})
		case *corev1.ReplicationController:
			_, err = client.CoreV1().ReplicationControllers(workloadNamespace).Create(ctx, o, metav1.CreateOptions{})
		case *appsv1.ReplicaSet:
			_, err = client.AppsV1().ReplicaSets(workloadNamespace).Create(ctx, o, metav1.CreateOptions{})
		case *appsv1.Deployment:
			_, err = client.AppsV1().Deployments(workloadNamespace).Create(ctx, o, metav1.CreateOptions{})
		case *appsv1.DaemonSet:
			_, err = client.AppsV1().DaemonSets(workloadNamespace).Create(ctx, o, metav1.CreateOptions{})
		case *appsv1.StatefulSet:
			_, err = client.AppsV1().StatefulSets(workloadNamespace).Create(ctx, o, metav1.CreateOptions{})
		default:
			return fmt.Errorf("unexpected test workload manifest type %T", obj)
		}
		if err != nil {
			return fmt.Errorf("create test %T: %w", obj, err)
		}
	}

	snapshot, err := waitForWorkloadSnapshot(ctx, client, 1)
	if err != nil {
		return err
	}
	data, err := json.Marshal(snapshot)
	if err != nil {
		return err
	}
	_, err = client.CoreV1().ConfigMaps(workloadNamespace).Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: workloadSnapshotName},
		Data:       map[string]string{"snapshot": string(data)},
	}, metav1.CreateOptions{})
	return err
}

func verifyWorkloadSnapshot(ctx context.Context, client kubernetes.Interface) error {
	var cm *corev1.ConfigMap
	err := wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		var err error
		cm, err = client.CoreV1().ConfigMaps(workloadNamespace).Get(ctx, workloadSnapshotName, metav1.GetOptions{})
		if retryWorkloadRead(err) {
			return false, nil
		}
		return err == nil, err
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

	if err := scaleTestDeployment(ctx, client, 1); err != nil {
		return err
	}
	// The controller may remove either Deployment pod when scaling down.
	_, err = waitForWorkloadSnapshot(ctx, client, 1)
	return err
}

func scaleTestDeployment(ctx context.Context, client kubernetes.Interface, replicas int32) error {
	deployments := client.AppsV1().Deployments(workloadNamespace)
	return wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		scale, err := deployments.GetScale(ctx, "deployment", metav1.GetOptions{})
		if err == nil {
			scale.Spec.Replicas = replicas
			_, err = deployments.UpdateScale(ctx, "deployment", scale, metav1.UpdateOptions{})
		}
		if apierrors.IsConflict(err) || retryWorkloadRead(err) {
			return false, nil
		}
		return err == nil, err
	})
}

func waitForWorkloadSnapshot(ctx context.Context, client kubernetes.Interface, replicas int32) (*workloadSnapshot, error) {
	var snapshot *workloadSnapshot
	err := wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		var err error
		snapshot, err = readWorkloadSnapshot(ctx, client, replicas)
		if retryWorkloadRead(err) {
			return false, nil
		}
		return snapshot != nil, err
	})
	if err != nil {
		return nil, fmt.Errorf("wait for test workloads with %d Deployment replicas: %w", replicas, err)
	}
	return snapshot, nil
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
		Pods: make(map[types.UID]workloadPodState),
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
		state, ready := readWorkloadPod(pod)
		if !ready {
			return nil, nil
		}
		snapshot.Pods[pod.UID] = state
		counts[kind]++
	}
	for kind, expected := range map[string]int32{"rc": 1, "rs": 1, "deployment": replicas, "daemonset": ds.Status.DesiredNumberScheduled, "statefulset": 1} {
		if counts[kind] != expected {
			return nil, nil
		}
	}
	return snapshot, nil
}

func readWorkloadPod(pod corev1.Pod) (workloadPodState, bool) {
	if pod.UID == "" || pod.DeletionTimestamp != nil || pod.Spec.NodeName == "" || pod.Status.Phase != corev1.PodRunning ||
		len(pod.Spec.Containers) != len(pod.Status.ContainerStatuses) ||
		len(pod.Spec.InitContainers) != len(pod.Status.InitContainerStatuses) {
		return workloadPodState{}, false
	}
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
			state := workloadPodState{
				Node:     pod.Spec.NodeName,
				Revision: pod.Labels["pod-template-hash"] + "/" + pod.Labels["controller-revision-hash"],
				Restarts: make(map[string]int32),
			}
			for _, container := range pod.Status.ContainerStatuses {
				state.Restarts["container/"+container.Name] = container.RestartCount
			}
			for _, container := range pod.Status.InitContainerStatuses {
				state.Restarts["init/"+container.Name] = container.RestartCount
			}
			return state, true
		}
	}
	return workloadPodState{}, false
}

func checkOriginalWorkloadPods(original, current map[types.UID]workloadPodState) error {
	for uid, before := range original {
		after, ok := current[uid]
		if !ok {
			return fmt.Errorf("original test pod %s was replaced or removed", uid)
		}
		if !reflect.DeepEqual(before, after) {
			return fmt.Errorf("original test pod %s changed node, revision or restart count: before=%+v after=%+v", uid, before, after)
		}
	}
	return nil
}
