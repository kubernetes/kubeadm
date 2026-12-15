/*
Copyright 2019 The Kubernetes Authors.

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
	"fmt"
	"reflect"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/kubeadm/kinder/pkg/cluster/status"
)

type upgradeWorkload struct {
	kind string
	gvr  schema.GroupVersionResource
}

var (
	upgradeNamespaces = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
	upgradePods       = schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	upgradeLeases     = schema.GroupVersionResource{Group: "coordination.k8s.io", Version: "v1", Resource: "leases"}
	upgradeRevisions  = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "controllerrevisions"}
	upgradeDeployment = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	upgradeReplicaSet = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}
	upgradeWorkloads  = []upgradeWorkload{
		{"ReplicationController", schema.GroupVersionResource{Version: "v1", Resource: "replicationcontrollers"}},
		{"ReplicaSet", upgradeReplicaSet},
		{"Deployment", upgradeDeployment},
		{"DaemonSet", schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "daemonsets"}},
		{"StatefulSet", schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "statefulsets"}},
	}
)

const upgradeWorkloadLabel = "kinder.kubeadm.k8s.io/upgrade-workload"

type upgradeWorkloadCheck struct {
	api           dynamic.Interface
	namespace     string
	oldLeader     string
	controlPlanes []string
	before        upgradeSnapshot
}

type upgradeSnapshot struct {
	objects map[string]upgradeObject
	pods    map[string]upgradePod
}

type upgradeObject struct {
	uid                                       types.UID
	generation                                int64
	revision, currentRevision, updateRevision string
}

type upgradePod struct {
	uid                          types.UID
	node, revision, templateHash string
	restarts                     map[string]int64
}

func prepareUpgradeWorkloadCheck(c *status.Cluster, timeout time.Duration) (*upgradeWorkloadCheck, error) {
	cp := c.BootstrapControlPlane()
	cp.Infof("recording existing workloads before control-plane upgrade")
	config, err := clientcmd.BuildConfigFromFlags("", c.KubeConfigPath())
	if err != nil {
		return nil, err
	}
	config.Timeout = 10 * time.Second
	api, err := dynamic.NewForConfig(config)
	if err != nil {
		return nil, err
	}
	current, err := cp.KubeadmVersion()
	if err != nil {
		return nil, err
	}
	images, err := cp.Command("kubeadm", "config", "images", "list", "--kubernetes-version=v"+current.String()).Silent().RunAndCapture()
	if err != nil {
		return nil, err
	}
	image := ""
	for _, line := range images {
		line = strings.TrimSpace(line)
		if strings.Contains(line, "/pause:") {
			image = line
			break
		}
	}
	if image == "" {
		return nil, fmt.Errorf("no pause image in kubeadm image list")
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	check := &upgradeWorkloadCheck{api: api}
	for _, node := range c.ControlPlanes() {
		check.controlPlanes = append(check.controlPlanes, node.Name())
	}
	original, err := check.leader(ctx)
	check.oldLeader = original.holder
	if err != nil {
		return nil, err
	}
	if check.oldLeader == "" {
		return nil, fmt.Errorf("kube-controller-manager lease has no holder")
	}

	node := cp.Name()
	if workers := c.Workers(); len(workers) > 0 {
		node = workers[0].Name()
	}
	ns, err := api.Resource(upgradeNamespaces).Create(ctx, &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]interface{}{"generateName": "kinder-upgrade-workloads-"},
	}}, metav1.CreateOptions{})
	if err != nil {
		return nil, err
	}
	check.namespace = ns.GetName()
	ok := false
	defer func() {
		if !ok {
			if err := check.cleanup(); err != nil {
				cp.Infof("cleanup upgrade workloads: %v", err)
			}
		}
	}()
	for _, w := range upgradeWorkloads {
		_, err := api.Resource(w.gvr).Namespace(check.namespace).Create(ctx, makeUpgradeWorkload(w, image, node), metav1.CreateOptions{})
		if err != nil {
			return nil, fmt.Errorf("create %s: %w", w.kind, err)
		}
	}
	check.before, err = check.snapshot(ctx, 1)
	if err != nil {
		return nil, err
	}
	ok = true
	return check, nil
}

func makeUpgradeWorkload(w upgradeWorkload, image, node string) *unstructured.Unstructured {
	name := strings.ToLower(w.kind)
	labels := map[string]interface{}{upgradeWorkloadLabel: name}
	selector := map[string]interface{}{"matchLabels": labels}
	if w.kind == "ReplicationController" {
		selector = labels
	}
	spec := map[string]interface{}{
		"selector": selector,
		"template": map[string]interface{}{
			"metadata": map[string]interface{}{"labels": labels},
			"spec": map[string]interface{}{
				"nodeSelector": map[string]interface{}{"kubernetes.io/hostname": node},
				"tolerations": []interface{}{
					map[string]interface{}{"key": "node-role.kubernetes.io/control-plane", "operator": "Exists", "effect": "NoSchedule"},
					map[string]interface{}{"key": "node-role.kubernetes.io/master", "operator": "Exists", "effect": "NoSchedule"},
				},
				"containers": []interface{}{map[string]interface{}{
					"name": "pause", "image": image, "imagePullPolicy": "Never",
					"securityContext": map[string]interface{}{
						"allowPrivilegeEscalation": false, "runAsNonRoot": true, "runAsUser": int64(65535),
						"capabilities":   map[string]interface{}{"drop": []interface{}{"ALL"}},
						"seccompProfile": map[string]interface{}{"type": "RuntimeDefault"},
					},
				}},
			},
		},
	}
	if w.kind != "DaemonSet" {
		spec["replicas"] = int64(1)
	}
	if w.kind == "StatefulSet" {
		spec["serviceName"] = name
	}
	apiVersion := w.gvr.Version
	if w.gvr.Group != "" {
		apiVersion = w.gvr.Group + "/" + apiVersion
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": apiVersion, "kind": w.kind, "metadata": map[string]interface{}{"name": name, "labels": labels}, "spec": spec,
	}}
}

func (c *upgradeWorkloadCheck) cleanup() error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := c.api.Resource(upgradeNamespaces).Delete(ctx, c.namespace, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

type upgradeLeader struct {
	holder  string
	renewed time.Time
}

// record returns true only once the same leader has renewed its lease
// after it was first seen with a Ready, upgraded mirror Pod.
func (previous *upgradeLeader) record(current upgradeLeader) bool {
	ready := previous.holder == current.holder && current.renewed.After(previous.renewed)
	*previous = current
	return ready
}

func (c *upgradeWorkloadCheck) leader(ctx context.Context) (upgradeLeader, error) {
	obj, err := c.api.Resource(upgradeLeases).Namespace("kube-system").Get(ctx, "kube-controller-manager", metav1.GetOptions{})
	if err != nil {
		return upgradeLeader{}, err
	}
	id, _, err := unstructured.NestedString(obj.Object, "spec", "holderIdentity")
	if err != nil {
		return upgradeLeader{}, err
	}
	renew, _, err := unstructured.NestedString(obj.Object, "spec", "renewTime")
	if err != nil {
		return upgradeLeader{}, err
	}
	var stamp time.Time
	if renew != "" {
		stamp, err = time.Parse(time.RFC3339Nano, renew)
		if err != nil {
			return upgradeLeader{}, err
		}
	}
	return upgradeLeader{holder: id, renewed: stamp}, nil
}

func (c *upgradeWorkloadCheck) verify(target *version.Version, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var last string
	var readyLeader upgradeLeader
	err := wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		observed, err := c.leader(ctx)
		holder := observed.holder
		if apierrors.IsNotFound(err) {
			readyLeader = upgradeLeader{}
			return false, nil
		}
		if err != nil {
			return false, err
		}
		last = holder
		if holder == "" || holder == c.oldLeader || observed.renewed.IsZero() {
			readyLeader = upgradeLeader{}
			return false, nil
		}
		for _, node := range c.controlPlanes {
			if !strings.HasPrefix(holder, node+"_") {
				continue
			}
			pod, err := c.api.Resource(upgradePods).Namespace("kube-system").Get(ctx, "kube-controller-manager-"+node, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				readyLeader = upgradeLeader{}
				return false, nil
			}
			if err != nil {
				return false, err
			}
			items, _, _ := unstructured.NestedSlice(pod.Object, "spec", "containers")
			for _, item := range items {
				container, ok := item.(map[string]interface{})
				if !ok {
					continue
				}
				image, _, _ := unstructured.NestedString(container, "image")
				if container["name"] == "kube-controller-manager" && strings.HasSuffix(image, ":v"+kubernetesVersionToImageTag(target.String())) && upgradeReady(pod) {
					if readyLeader.holder != observed.holder {
						// Seed after observing Ready, not from the lease fetched before
						// the mirror Pod. An intervening old leader may still be in it.
						seed, err := c.leader(ctx)
						if apierrors.IsNotFound(err) {
							readyLeader = upgradeLeader{}
							return false, nil
						}
						if err != nil {
							return false, err
						}
						if seed.holder == observed.holder && !seed.renewed.IsZero() {
							readyLeader = seed
						} else {
							readyLeader = upgradeLeader{}
						}
						return false, nil
					}
					return readyLeader.record(observed), nil
				}
			}
		}
		readyLeader = upgradeLeader{}
		return false, nil
	})
	if err != nil {
		return fmt.Errorf("wait for upgraded kube-controller-manager leader (old=%q, last=%q): %w", c.oldLeader, last, err)
	}
	after, err := c.snapshot(ctx, 1)
	if err != nil {
		return err
	}
	if err = compareUpgradeSnapshots(c.before, after); err != nil {
		return err
	}
	deployments := c.api.Resource(upgradeDeployment).Namespace(c.namespace)
	for _, replicas := range []int{2, 1} {
		body := []byte(fmt.Sprintf(`{"spec":{"replicas":%d}}`, replicas))
		if _, err := deployments.Patch(ctx, "deployment", types.MergePatchType, body, metav1.PatchOptions{}, "scale"); err != nil {
			return err
		}
		scaled, err := c.snapshot(ctx, replicas)
		if err != nil {
			return err
		}
		// The extra pod proves the new leader has reconciled. Check the original
		// pods again before scale-down, which is allowed to remove either pod.
		if replicas == 2 {
			for name, original := range after.pods {
				if current, ok := scaled.pods[name]; !ok || !reflect.DeepEqual(original, current) {
					return fmt.Errorf("existing Pod %q changed while the new controller reconciled: before=%+v, after=%+v", name, original, current)
				}
			}
			for name, original := range after.objects {
				current, ok := scaled.objects[name]
				if !ok || current.uid != original.uid || current.revision != original.revision ||
					current.currentRevision != original.currentRevision || current.updateRevision != original.updateRevision {
					return fmt.Errorf("workload %q revision changed while the new controller reconciled: before=%+v, after=%+v", name, original, current)
				}
			}
		}
	}
	fmt.Printf("Verified five workloads across the control-plane upgrade; Deployment scaled up and back down with new leader %s\n", last)
	return nil
}

func (c *upgradeWorkloadCheck) snapshot(ctx context.Context, deploymentReplicas int) (upgradeSnapshot, error) {
	var out upgradeSnapshot
	err := wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		next := upgradeSnapshot{objects: map[string]upgradeObject{}, pods: map[string]upgradePod{}}
		pods, err := c.api.Resource(upgradePods).Namespace(c.namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			return false, err
		}
		counts := map[string]int{}
		for i := range pods.Items {
			p := &pods.Items[i]
			if p.GetDeletionTimestamp() != nil || !upgradeReady(p) {
				return false, nil
			}
			labels := p.GetLabels()
			counts[labels[upgradeWorkloadLabel]]++
			node, _, _ := unstructured.NestedString(p.Object, "spec", "nodeName")
			info := upgradePod{uid: p.GetUID(), node: node, revision: labels["controller-revision-hash"], templateHash: labels["pod-template-hash"], restarts: map[string]int64{}}
			for _, key := range []string{"containerStatuses", "initContainerStatuses"} {
				items, _, _ := unstructured.NestedSlice(p.Object, "status", key)
				for _, item := range items {
					status, ok := item.(map[string]interface{})
					if !ok {
						continue
					}
					name, _, _ := unstructured.NestedString(status, "name")
					n, _, _ := unstructured.NestedInt64(status, "restartCount")
					info.restarts[key+"/"+name] = n
				}
			}
			next.pods[p.GetName()] = info
		}
		for _, w := range upgradeWorkloads {
			name := strings.ToLower(w.kind)
			want := 1
			if w.kind == "Deployment" {
				want = deploymentReplicas
			}
			if counts[name] != want {
				return false, nil
			}
			obj, err := c.api.Resource(w.gvr).Namespace(c.namespace).Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return false, err
			}
			obs, found, _ := unstructured.NestedInt64(obj.Object, "status", "observedGeneration")
			if found && obs < obj.GetGeneration() {
				return false, nil
			}
			cur, _, _ := unstructured.NestedString(obj.Object, "status", "currentRevision")
			upd, _, _ := unstructured.NestedString(obj.Object, "status", "updateRevision")
			rev := obj.GetAnnotations()["deployment.kubernetes.io/revision"]
			if (w.kind == "Deployment" && rev == "") || (w.kind == "StatefulSet" && (cur == "" || cur != upd)) {
				return false, nil
			}
			next.objects[name] = upgradeObject{uid: obj.GetUID(), generation: obj.GetGeneration(), revision: rev, currentRevision: cur, updateRevision: upd}
		}
		for _, gvr := range []schema.GroupVersionResource{upgradeReplicaSet, upgradeRevisions} {
			items, err := c.api.Resource(gvr).Namespace(c.namespace).List(ctx, metav1.ListOptions{})
			if err != nil {
				return false, err
			}
			for i := range items.Items {
				obj := &items.Items[i]
				rev, _, _ := unstructured.NestedInt64(obj.Object, "revision")
				next.objects[gvr.Resource+"/"+obj.GetName()] = upgradeObject{uid: obj.GetUID(), generation: obj.GetGeneration(), revision: fmt.Sprintf("%d/%s", rev, obj.GetAnnotations()["deployment.kubernetes.io/revision"])}
			}
		}
		out = next
		return true, nil
	})
	if err != nil {
		return out, fmt.Errorf("wait for workload Pods and revisions: %w", err)
	}
	return out, nil
}

func upgradeReady(pod *unstructured.Unstructured) bool {
	items, _, _ := unstructured.NestedSlice(pod.Object, "status", "conditions")
	for _, item := range items {
		c, ok := item.(map[string]interface{})
		if ok && c["type"] == "Ready" && c["status"] == "True" {
			return true
		}
	}
	return false
}

func compareUpgradeSnapshots(before, after upgradeSnapshot) error {
	if !reflect.DeepEqual(before.objects, after.objects) {
		return fmt.Errorf("workload identity, generation or revision changed: before=%+v; after=%+v", before.objects, after.objects)
	}
	if !reflect.DeepEqual(before.pods, after.pods) {
		return fmt.Errorf("workload Pod identity, node, revision or restart count changed: before=%+v; after=%+v", before.pods, after.pods)
	}
	return nil
}
