package main

import (
	"strings"
	"testing"
)

// Endpoint replicas from the CLI (ADR-0038): launched with -replicas, listed with their endpoint, and
// scaled and stopped by the endpoint's name, which its replicas share but which names the endpoint.
func TestCLIReplicas(t *testing.T) {
	h := newCLIHarness(t)
	model := []string{"-image", "openai-endpoint", "-class", "l40s-48gb", "-model", "hf://Qwen/Qwen2.5-0.5B-Instruct"}
	out := h.must(append([]string{"launch", "endpoint", "llm", "-replicas", "2"}, model...)...)
	if !strings.Contains(out, "2 replicas of 1 × l40s-48gb") {
		t.Errorf("launch said %q; want how many replicas", out)
	}
	h.reconcile()
	if list := h.must("workloads"); !strings.Contains(list, "llm (2 replicas)") || !strings.Contains(list, "llm (replica 2)") {
		t.Errorf("workloads:\n%s\nwant the endpoint with its count, and its replica", list)
	}
	if out := h.must("scale", "llm", "1"); !strings.Contains(out, "llm (") || !strings.Contains(out, "1 replica(s), running") {
		t.Errorf("scale said %q", out)
	}
	if out := h.must("stop", "llm"); !strings.Contains(out, ": stopping") {
		t.Errorf("stop by name said %q; want the endpoint stopping", out)
	}
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"scale", "llm", "two"}, "replicas is a number"},
		{[]string{"scale", "llm"}, "usage: einsora scale"},
		{[]string{"scale", "llm", "9"}, "replicas must be between 1 and 8"},
		{[]string{"launch", "notebook", "nb", "-image", "pytorch-notebook", "-class", "l40s-48gb", "-replicas", "2"},
			"replicas is only valid for model endpoints"},
	} {
		if _, err := h.run("", c.args...); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("einsora %s = %v; want %q", strings.Join(c.args, " "), err, c.want)
		}
	}
}
