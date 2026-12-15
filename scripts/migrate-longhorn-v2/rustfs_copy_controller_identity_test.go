package main

import "testing"

func TestRustFSControllerRequiresSeparateServiceAccountCredentials(t *testing.T) {
	tests := []struct {
		args []any
		want bool
	}{
		{args: []any{"--use-service-account-credentials"}, want: true},
		{args: []any{"--use-service-account-credentials=true"}, want: true},
		{args: []any{"--use-service-account-credentials=false"}},
		{args: []any{"--use-service-account-credentials=true", "--use-service-account-credentials=false"}},
		{args: []any{"--profiling=false"}},
	}
	const component = "kube-controller-manager"
	for _, tt := range tests {
		pod := object{"spec": object{"containers": []any{object{
			"name": component, "command": []any{component}, "args": tt.args,
		}}}}
		if got := rustFSControllerUsesServiceAccount(pod, component); got != tt.want {
			t.Errorf("controller arguments %v yielded %t, want %t", tt.args, got, tt.want)
		}
	}
}
