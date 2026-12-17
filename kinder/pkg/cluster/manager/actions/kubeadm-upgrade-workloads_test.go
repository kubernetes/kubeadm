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
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/util/version"
)

func TestMakeUpgradeWorkload(t *testing.T) {
	for _, w := range upgradeWorkloads {
		t.Run(w.kind, func(t *testing.T) {
			o := makeUpgradeWorkload(w, "registry.k8s.io/pause:3.10", "kinder-worker")
			if o.GetKind() != w.kind || o.GetName() != strings.ToLower(w.kind) {
				t.Fatalf("wrong workload identity: %s %s", o.GetKind(), o.GetName())
			}
			spec := o.Object["spec"].(map[string]interface{})
			selector := spec["selector"].(map[string]interface{})
			if w.kind != "ReplicationController" {
				selector = selector["matchLabels"].(map[string]interface{})
			}
			if selector[upgradeWorkloadLabel] != o.GetName() {
				t.Fatal("selector is not isolated per workload")
			}
			template := spec["template"].(map[string]interface{})["spec"].(map[string]interface{})
			container := template["containers"].([]interface{})[0].(map[string]interface{})
			if container["imagePullPolicy"] != "Never" || container["image"] != "registry.k8s.io/pause:3.10" {
				t.Fatalf("unexpected runtime image settings: %v", container)
			}
			if template["nodeSelector"].(map[string]interface{})["kubernetes.io/hostname"] != "kinder-worker" {
				t.Fatal("workload is not constrained to the worker")
			}
		})
	}
}

func TestCompareUpgradeSnapshots(t *testing.T) {
	makeSnapshot := func() upgradeSnapshot {
		return upgradeSnapshot{
			objects: map[string]upgradeObject{"deployment": {uid: "dep", generation: 1, revision: "1"}},
			pods:    map[string]upgradePod{"pod": {uid: "original", node: "worker", restarts: map[string]int64{"pause": 0}}},
		}
	}
	if err := compareUpgradeSnapshots(makeSnapshot(), makeSnapshot()); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name   string
		mutate func(upgradeSnapshot)
	}{
		{"revision", func(s upgradeSnapshot) { o := s.objects["deployment"]; o.revision = "2"; s.objects["deployment"] = o }},
		{"generation", func(s upgradeSnapshot) { o := s.objects["deployment"]; o.generation++; s.objects["deployment"] = o }},
		{"pod UID", func(s upgradeSnapshot) { p := s.pods["pod"]; p.uid = "replacement"; s.pods["pod"] = p }},
		{"restart count", func(s upgradeSnapshot) { s.pods["pod"].restarts["pause"] = 1 }},
		{"removed pod", func(s upgradeSnapshot) { delete(s.pods, "pod") }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			after := makeSnapshot()
			tt.mutate(after)
			if err := compareUpgradeSnapshots(makeSnapshot(), after); err == nil {
				t.Fatal("undetected workload mutation")
			}
		})
	}
}

func TestUpgradeLeaderRequiresPostReadinessRenewal(t *testing.T) {
	start := time.Unix(1, 0)
	var leader upgradeLeader
	if leader.record(upgradeLeader{holder: "cp-2_old", renewed: start}) {
		t.Fatal("an intervening pre-upgrade holder was accepted without renewing")
	}
	if leader.record(upgradeLeader{holder: "cp-2_old", renewed: start}) {
		t.Fatal("repeated stale lease was accepted")
	}
	if leader.record(upgradeLeader{holder: "cp-2_new", renewed: start.Add(time.Second)}) {
		t.Fatal("a newly observed holder was accepted without a subsequent renewal")
	}
	if !leader.record(upgradeLeader{holder: "cp-2_new", renewed: start.Add(2 * time.Second)}) {
		t.Fatal("fresh renewal by the observed upgraded holder was rejected")
	}
}

func TestWaitForUpgradeLeader(t *testing.T) {
	const targetTag = "v1.39.0-alpha.0.255_0e29604183f53c"
	target := version.MustParseSemantic("v1.39.0-alpha.0.255+0e29604183f53c")
	for _, tt := range []struct {
		name, oldVersion, holder, imageTag string
		ready, renew, want                 bool
	}{
		{"same version keeps holder", target.String(), "cp_old", targetTag, true, true, true},
		{"new build rejects old holder", "1.39.0-alpha.0.255+abc123", "cp_old", targetTag, true, true, false},
		{"new build accepts new holder", "1.39.0-alpha.0.255+abc123", "cp_new", targetTag, true, true, true},
		{"same version rejects stale lease", target.String(), "cp_old", targetTag, true, false, false},
		{"same version rejects unready pod", target.String(), "cp_old", targetTag, false, true, false},
		{"rejects wrong image", target.String(), "cp_old", "v1.38.0", true, true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			leaseReads := 0
			check := upgradeWorkloadCheck{
				oldLeader: "cp_old", oldVersion: tt.oldVersion, controlPlanes: []string{"cp"},
				kubectl: func(_ context.Context, _ []byte, args ...string) ([]byte, error) {
					switch args[1] {
					case "leases.coordination.k8s.io":
						leaseReads++
						// Read #2 seeds a Ready leader. Read #3 cannot pass
						// until it sees an actual renewal by the same holder.
						stamp := time.Unix(1, 0).UTC()
						if tt.renew && leaseReads >= 4 {
							stamp = stamp.Add(time.Second)
						}
						return json.Marshal(map[string]any{
							"apiVersion": "coordination.k8s.io/v1", "kind": "Lease",
							"spec": map[string]any{"holderIdentity": tt.holder, "renewTime": stamp.Format(time.RFC3339Nano)},
						})
					case "pods":
						status := "False"
						if tt.ready {
							status = "True"
						}
						return json.Marshal(map[string]any{
							"apiVersion": "v1", "kind": "Pod",
							"spec": map[string]any{"containers": []any{map[string]string{
								"name": "kube-controller-manager", "image": "registry.k8s.io/kube-controller-manager:" + tt.imageTag,
							}}},
							"status": map[string]any{"conditions": []any{map[string]string{"type": "Ready", "status": status}}},
						})
					default:
						return nil, fmt.Errorf("unexpected kubectl command: %v", args)
					}
				},
			}
			ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
			defer cancel()
			holder, err := check.waitForUpgradeLeader(ctx, target, time.Millisecond)
			if tt.want {
				if err != nil || holder != tt.holder || leaseReads < 4 {
					t.Fatalf("holder = %q, reads = %d, err = %v", holder, leaseReads, err)
				}
			} else if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("want deadline exceeded, got %v", err)
			}
		})
	}
}

func TestPollUpgradeObservation(t *testing.T) {
	readErr := errors.New("API server temporarily unavailable")
	invalid := errors.New("invalid observation")
	t.Run("recover", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		calls := 0
		err := pollUpgradeObservation(ctx, time.Millisecond, func(context.Context) (bool, error) {
			calls++
			if calls == 1 {
				return false, upgradeObservationError{readErr}
			}
			return true, nil
		})
		if err != nil || calls != 2 {
			t.Fatalf("calls = %d, err = %v", calls, err)
		}
	})
	t.Run("bounded", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		err := pollUpgradeObservation(ctx, time.Millisecond, func(context.Context) (bool, error) {
			return false, upgradeObservationError{readErr}
		})
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), readErr.Error()) {
			t.Fatalf("want timeout with last read error, got %v", err)
		}
	})
	t.Run("does not hide invalid responses", func(t *testing.T) {
		calls := 0
		err := pollUpgradeObservation(context.Background(), time.Millisecond, func(context.Context) (bool, error) {
			calls++
			return false, invalid
		})
		if err != invalid || calls != 1 {
			t.Fatalf("calls = %d, err = %v", calls, err)
		}
	})
}
