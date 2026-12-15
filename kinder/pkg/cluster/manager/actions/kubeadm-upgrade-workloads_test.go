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
	"strings"
	"testing"
	"time"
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
