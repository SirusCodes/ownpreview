package deploy

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestNewInterceptorRouteHasColdStartLoadingPage(t *testing.T) {
	route := newInterceptorRoute(
		DeployRequest{Host: "preview.local.test"},
		"preview-v1",
		"default",
		map[string]string{"app": "preview-v1"},
	)

	body, found, err := unstructured.NestedString(route.Object, "spec", "coldStart", "placeholder", "response", "body")
	if err != nil || !found {
		t.Fatalf("loading page body missing: found=%v, error=%v", found, err)
	}
	if !strings.Contains(body, "<h1>Your preview is starting</h1>") {
		t.Errorf("loading page body does not include startup message")
	}

	headers, found, err := unstructured.NestedStringMap(route.Object, "spec", "coldStart", "placeholder", "response", "headers")
	if err != nil || !found {
		t.Fatalf("loading page headers missing: found=%v, error=%v", found, err)
	}
	if got := headers["Content-Type"]; got != "text/html; charset=utf-8" {
		t.Errorf("Content-Type = %q, want text/html; charset=utf-8", got)
	}
	if got := headers["Refresh"]; got != "5" {
		t.Errorf("Refresh = %q, want 5", got)
	}

	statusCode, found, err := unstructured.NestedInt64(route.Object, "spec", "coldStart", "placeholder", "response", "statusCode")
	if err != nil || !found {
		t.Fatalf("loading page status code missing: found=%v, error=%v", found, err)
	}
	if statusCode != 503 {
		t.Errorf("statusCode = %d, want 503", statusCode)
	}
}
