package collect

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

func TestPodRequests(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	c := func(cpu string, sidecar bool) corev1.Container {
		out := corev1.Container{Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu)}}}
		if sidecar {
			out.RestartPolicy = &always
		}
		return out
	}
	tests := []struct {
		name      string
		init, app []corev1.Container
		want      int64
	}{
		{"app containers add up", nil, []corev1.Container{c("500m", false), c("100m", false)}, 600},
		{"the largest init container", []corev1.Container{c("900m", false), c("700m", false)}, []corev1.Container{c("500m", false)}, 900},
		{"sidecars run next to the app", []corev1.Container{c("400m", true), c("400m", true)}, []corev1.Container{c("500m", false)}, 1300},
		{"an init container next to an earlier sidecar", []corev1.Container{c("400m", true), c("1", false)}, []corev1.Container{c("500m", false)}, 1400},
		{"an init container before the sidecar", []corev1.Container{c("1", false), c("400m", true)}, []corev1.Container{c("500m", false)}, 1000},
	}
	for _, tt := range tests {
		if cpu, _ := podRequests(&corev1.Pod{Spec: corev1.PodSpec{InitContainers: tt.init, Containers: tt.app}}); cpu != tt.want {
			t.Errorf("%s: %dm, want %dm", tt.name, cpu, tt.want)
		}
	}
}
