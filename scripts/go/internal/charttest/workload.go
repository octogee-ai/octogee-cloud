package charttest

import (
	"testing"
)

// PodTemplate returns the pod template of a workload, or nil for other kinds.
func PodTemplate(object Object) Object {
	path := ""
	switch object.Kind() {
	case "Deployment", "StatefulSet", "DaemonSet", "Job":
		path = "spec.template"
	case "CronJob":
		path = "spec.jobTemplate.spec.template"
	case "Pod":
		return object
	default:
		return nil
	}
	template, _ := At(object, path).(map[string]any)
	return template
}

func PodSpec(object Object) Object {
	spec, _ := At(PodTemplate(object), "spec").(map[string]any)
	return spec
}

// Containers lists init containers first, in the order the kubelet starts them.
func Containers(object Object) []Object {
	spec := PodSpec(object)
	return append(List(spec, "initContainers"), List(spec, "containers")...)
}

func Container(t testing.TB, object Object, name string) Object {
	t.Helper()
	return Named(t, Containers(object), name)
}

func Named(t testing.TB, items []Object, name string) Object {
	t.Helper()
	item := Lookup(items, name)
	if item == nil {
		t.Fatalf("no item named %s", name)
	}
	return item
}

func Lookup(items []Object, name string) Object {
	for _, item := range items {
		if Text(item, "name") == name {
			return item
		}
	}
	return nil
}

// Env maps each variable to its literal value, or to "secret:NAME/KEY" when it comes from a Secret.
func Env(container Object) map[string]string {
	env := map[string]string{}
	for _, entry := range List(container, "env") {
		value := Text(entry, "value")
		if secret := At(entry, "valueFrom.secretKeyRef"); secret != nil {
			value = "secret:" + Text(secret, "name") + "/" + Text(secret, "key")
		} else if field := Text(entry, "valueFrom.fieldRef.fieldPath"); field != "" {
			value = "field:" + field
		}
		env[Text(entry, "name")] = value
	}
	return env
}

// WantEnv compares only the variables the test names. The value "-" means the variable is not set.
func WantEnv(t testing.TB, label string, container Object, want map[string]string) {
	t.Helper()
	env := Env(container)
	for name, expected := range want {
		got, set := env[name]
		if !set {
			got = "-"
		}
		if got != expected {
			t.Errorf("%s: %s = %q, want %q", label, name, got, expected)
		}
	}
}
