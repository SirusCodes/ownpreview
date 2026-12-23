package deploy

import (
	"context"
	"fmt"
	"log/slog"
	"ownpreview/image"
	"ownpreview/internal/utils"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

type DeployRequest struct {
	Image    string
	Registry image.Registry
	AppName  string
	Version  string
	AppPort  int32
	Host     string
}

type Deployer interface {
	Deploy(ctx context.Context, req DeployRequest) error
}

const loadingPageHTML = `<!doctype html>
<html lang="en">
<head>
	<meta charset="utf-8">
	<meta name="viewport" content="width=device-width, initial-scale=1">
	<title>Starting your preview</title>
	<style>
		:root { color-scheme: light dark; font: 16px system-ui, sans-serif; }
		body { min-height: 100vh; margin: 0; display: grid; place-items: center; background: #101827; color: #f3f4f6; }
		main { max-width: 32rem; padding: 2rem; text-align: center; }
		.spinner { width: 2.5rem; height: 2.5rem; margin: 0 auto 1.5rem; border: 4px solid #475569; border-top-color: #60a5fa; border-radius: 50%; animation: spin 0.8s linear infinite; }
		h1 { margin: 0 0 0.75rem; font-size: 1.5rem; }
		p { margin: 0; color: #cbd5e1; line-height: 1.6; }
		@keyframes spin { to { transform: rotate(360deg); } }
		@media (prefers-reduced-motion: reduce) { .spinner { animation: none; } }
	</style>
</head>
<body>
	<main>
		<div class="spinner" role="status" aria-label="Loading"></div>
		<h1>Your preview is starting</h1>
		<p>We're waking up your application. This page will refresh automatically.</p>
	</main>
</body>
</html>`

type k8sDeployer struct {
	client    *kubernetes.Clientset
	dynClient *dynamic.DynamicClient
	namespace string
	logger    *slog.Logger
}

func NewK8sDeployer(client *kubernetes.Clientset, namespace string, dynClient *dynamic.DynamicClient) Deployer {
	return &k8sDeployer{
		client:    client,
		namespace: namespace,
		dynClient: dynClient,
		logger:    utils.NewLogger("deployer"),
	}
}

func (kd *k8sDeployer) Deploy(ctx context.Context, req DeployRequest) error {
	appName := fmt.Sprintf("%s-%s", req.AppName, req.Version)
	labels := map[string]string{"app": appName, "ownpreview.io/version": req.Version}

	imageName := req.Image
	if imageName == "" || imageName == req.AppName {
		if req.Registry != nil {
			imageName = fmt.Sprintf("%s/%s:%s", req.Registry.GetRegistryURL(), req.AppName, req.Version)
		}
	}

	log := kd.logger.With("app", appName, "namespace", kd.namespace)
	log.DebugContext(ctx, "creating deployment")

	deployment := &appsv1.Deployment{
		Name:      appName,
		Namespace: kd.namespace,
		Labels:    labels,
		Spec: appsv1.DeploymentSpec{
			Replicas: new(int32(0)),
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				Labels: labels,
				Spec: corev1.PodSpec{
					ImagePullSecrets: []corev1.LocalObjectReference{{Name: "registry-creds"}},
					Containers: []corev1.Container{
						{
							Name:  "app",
							Image: imageName,
							Ports: []corev1.ContainerPort{{ContainerPort: req.AppPort}},
							ReadinessProbe: &corev1.Probe{
								TCPSocket: &corev1.TCPSocketAction{
									Port: intstr.FromInt32(req.AppPort),
								},
								InitialDelaySeconds: 1,
								PeriodSeconds:       2,
							},
						},
					},
				},
			},
		},
	}

	if _, err := kd.client.AppsV1().Deployments(kd.namespace).Create(ctx, deployment, metav1.CreateOptions{}); err != nil {
		return fmt.Errorf("create deployment: %w", err)
	}
	log.DebugContext(ctx, "deployment created")

	log.DebugContext(ctx, "creating service")
	service := &corev1.Service{
		Name:      appName,
		Namespace: kd.namespace,
		Labels:    labels,
		Spec: corev1.ServiceSpec{
			Selector: labels,
			Ports: []corev1.ServicePort{
				{
					Name:       "http",
					Port:       80,
					TargetPort: intstr.FromInt32(req.AppPort),
				},
			},
		},
	}

	if _, err := kd.client.CoreV1().Services(kd.namespace).Create(ctx, service, metav1.CreateOptions{}); err != nil {
		return fmt.Errorf("create service: %w", err)
	}
	log.DebugContext(ctx, "service created")

	kedaMetadata := map[string]any{
		"name":      appName,
		"namespace": kd.namespace,
		"labels":    labels,
	}

	interceptorRoute := newInterceptorRoute(req, appName, kd.namespace, labels)

	irGVR := schema.GroupVersionResource{
		Group:    "http.keda.sh",
		Version:  "v1beta1",
		Resource: "interceptorroutes",
	}

	log.DebugContext(ctx, "creating InterceptorRoute (v1beta1)")
	if _, err := kd.dynClient.Resource(irGVR).Namespace(kd.namespace).Create(ctx, interceptorRoute, metav1.CreateOptions{}); err != nil {
		return fmt.Errorf("create InterceptorRoute (v1beta1): %w", err)
	}
	log.DebugContext(ctx, "interceptor route created")

	scaledObject := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "keda.sh/v1alpha1",
			"kind":       "ScaledObject",
			"metadata":   kedaMetadata,
			"spec": map[string]any{
				"scaleTargetRef": map[string]any{
					"name": appName,
				},
				"minReplicaCount": int64(0),
				"maxReplicaCount": int64(2),
				"cooldownPeriod":  int64(300), // Scales back to 0 after 5 minutes of no traffic
				"triggers": []any{
					map[string]any{
						"type": "external",
						"metadata": map[string]any{
							"scalerAddress":    "keda-add-ons-http-external-scaler.keda.svc.cluster.local:9090",
							"interceptorRoute": appName,
						},
					},
				},
			},
		},
	}

	soGVR := schema.GroupVersionResource{
		Group:    "keda.sh",
		Version:  "v1alpha1",
		Resource: "scaledobjects",
	}

	log.DebugContext(ctx, "creating ScaledObject (v1alpha1)")
	if _, err := kd.dynClient.Resource(soGVR).Namespace(kd.namespace).Create(ctx, scaledObject, metav1.CreateOptions{}); err != nil {
		return fmt.Errorf("create ScaledObject: %w", err)
	}
	log.DebugContext(ctx, "scaled object created")

	return nil
}

func newInterceptorRoute(req DeployRequest, appName, namespace string, labels map[string]string) *unstructured.Unstructured {
	return &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "http.keda.sh/v1beta1",
			"kind":       "InterceptorRoute",
			"metadata": map[string]any{
				"name":      appName,
				"namespace": namespace,
				"labels":    labels,
			},
			"spec": map[string]any{
				"target": map[string]any{
					"service": appName,
					"port":    int64(80),
				},
				"rules": []any{
					map[string]any{
						"hosts": []any{req.Host},
					},
				},
				"scalingMetric": map[string]any{
					"requestRate": map[string]any{
						"targetValue": int64(100),
						"window":      "1m",
						"granularity": "1s",
					},
				},
				"coldStart": map[string]any{
					"placeholder": map[string]any{
						"response": map[string]any{
							"body": loadingPageHTML,
							"headers": map[string]any{
								"Content-Type": "text/html; charset=utf-8",
								"Refresh":      "5",
							},
							"statusCode": int64(503),
						},
					},
				},
			},
		},
	}
}
