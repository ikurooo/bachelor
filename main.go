package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/util/homedir"
)

type BenchRecord struct {
	Timestamp     string  `json:"timestamp"`
	Method        string  `json:"method"`
	Path          string  `json:"path"`
	BytesIn       int     `json:"bytes_in"`
	Runtime       string  `json:"runtime"`
	StartMode     string  `json:"start_mode"`
	PodName       string  `json:"pod_name"`
	Status        int     `json:"status"`
	PodIPMs       float64 `json:"pod_ip_ms"`
	RuntimeInitMs float64 `json:"runtime_init_ms"`
	DurationMs    float64 `json:"duration_ms"`
}

func main() {
	namespace := flag.String("namespace", "default", "Kubernetes namespace")
	runs := flag.Int("runs", 100, "Number of interleaved spin/runc runs")
	outPath := flag.String("out", "k3s_direct_timings.jsonl", "Output JSONL file")
	spinImage := flag.String("spin-image", "ttl.sh/hello-spin:24h", "Spin container image")
	runcImage := flag.String("runc-image", "rust-native:latest", "Runc container image")
	flag.Parse()

	kubeconfig := os.Getenv("KUBECONFIG")
	if kubeconfig == "" {
		kubeconfig = filepath.Join(homedir.HomeDir(), ".kube", "config")
	}
	cfg, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		panic(err)
	}
	clientset, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		panic(err)
	}

	httpClient := &http.Client{Timeout: 500 * time.Millisecond}

	f, err := os.OpenFile(*outPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		panic(err)
	}
	defer f.Close()
	enc := json.NewEncoder(f)

	for i := 1; i <= *runs; i++ {
		for _, rt := range []string{"spin", "runc"} {
			rec, err := measurePod(context.Background(), clientset, httpClient, *namespace, rt, *spinImage, *runcImage)
			if err != nil {
				fmt.Fprintf(os.Stderr, "run %d (%s) error: %v\n", i, rt, err)
				continue
			}
			_ = enc.Encode(rec)
			fmt.Printf("run=%d runtime=%s pod_ip_ms=%.3f runtime_init_ms=%.3f total_ms=%.3f\n",
				i, rec.Runtime, rec.PodIPMs, rec.RuntimeInitMs, rec.DurationMs)
		}
	}
}

func measurePod(
	ctx context.Context,
	cs *kubernetes.Clientset,
	httpClient *http.Client,
	namespace, runtimeName, spinImage, runcImage string,
) (BenchRecord, error) {
	podName := fmt.Sprintf("direct-%s-%d", runtimeName, time.Now().UnixNano())
	pod, port := buildPodSpec(podName, namespace, runtimeName, spinImage, runcImage)

	// Start timer right before API Create call (same as SmartBroker)
	tStart := time.Now()
	if _, err := cs.CoreV1().Pods(namespace).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		return BenchRecord{}, err
	}

	// Ensure cleanup after measurement
	defer func() {
		grace := int64(0)
		_ = cs.CoreV1().Pods(namespace).Delete(context.Background(), podName, metav1.DeleteOptions{
			GracePeriodSeconds: &grace,
		})
		waitForDeletion(context.Background(), cs, namespace, podName)
	}()

	// 1. Watch Pod until status.podIP is assigned
	podIP, err := waitForPodIP(ctx, cs, namespace, podName)
	if err != nil {
		return BenchRecord{}, err
	}
	tPodIP := time.Now()

	// 2. Poll Pod IP directly until HTTP 200 OK
	targetURL := fmt.Sprintf("http://%s:%d/hello", podIP, port)
	status := 0
	for {
		resp, err := httpClient.Get(targetURL)
		if err == nil {
			status = resp.StatusCode
			_ = resp.Body.Close()
			if status == http.StatusOK {
				break
			}
		}
		if time.Since(tStart) > 30*time.Second {
			return BenchRecord{}, fmt.Errorf("timeout waiting for %s", targetURL)
		}
		time.Sleep(2 * time.Millisecond)
	}
	tReady := time.Now()

	podIPMs := float64(tPodIP.Sub(tStart).Microseconds()) / 1000.0
	runtimeInitMs := float64(tReady.Sub(tPodIP).Microseconds()) / 1000.0
	totalMs := float64(tReady.Sub(tStart).Microseconds()) / 1000.0

	return BenchRecord{
		Timestamp:     time.Now().UTC().Format(time.RFC3339Nano),
		Method:        "GET",
		Path:          "/hello",
		BytesIn:       0,
		Runtime:       runtimeName,
		StartMode:     "cold",
		PodName:       podName,
		Status:        status,
		PodIPMs:       podIPMs,
		RuntimeInitMs: runtimeInitMs,
		DurationMs:    totalMs,
	}, nil
}

func buildPodSpec(name, namespace, runtimeName, spinImage, runcImage string) (*corev1.Pod, int) {
	labels := map[string]string{"benchmark": "direct", "runtime": runtimeName}
	if runtimeName == "spin" {
		rc := "spin"
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: labels},
			Spec: corev1.PodSpec{
				RuntimeClassName: &rc,
				RestartPolicy:    corev1.RestartPolicyNever,
				Containers: []corev1.Container{{
					Name:            "app",
					Image:           spinImage,
					ImagePullPolicy: corev1.PullIfNotPresent,
					Command:         []string{"/"},
					Env:             []corev1.EnvVar{{Name: "SPIN_HTTP_LISTEN_ADDR", Value: "0.0.0.0:80"}},
				}},
			},
		}, 80
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: labels},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			Containers: []corev1.Container{{
				Name:            "app",
				Image:           runcImage,
				ImagePullPolicy: corev1.PullIfNotPresent,
			}},
		},
	}, 3000
}

func waitForPodIP(ctx context.Context, cs *kubernetes.Clientset, namespace, podName string) (string, error) {
	watchCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	w, err := cs.CoreV1().Pods(namespace).Watch(watchCtx, metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("metadata.name", podName).String(),
	})
	if err != nil {
		return "", err
	}
	defer w.Stop()

	for event := range w.ResultChan() {
		if pod, ok := event.Object.(*corev1.Pod); ok && pod.Status.PodIP != "" {
			return pod.Status.PodIP, nil
		}
	}
	return "", fmt.Errorf("watch closed before pod %s received an IP", podName)
}

func waitForDeletion(ctx context.Context, cs *kubernetes.Clientset, namespace, podName string) {
	for i := 0; i < 100; i++ {
		if _, err := cs.CoreV1().Pods(namespace).Get(ctx, podName, metav1.GetOptions{}); err != nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}
