package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/watch"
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
	NodeName      string  `json:"node_name"`
	Scheduled     bool    `json:"scheduled"`
	Status        int     `json:"status"`
	PodIPMs       float64 `json:"pod_ip_ms"`
	ReadyMs       float64 `json:"ready_ms"`
	RuntimeInitMs float64 `json:"runtime_init_ms"`
	DurationMs    float64 `json:"duration_ms"`
}

func main() {
	namespace := flag.String("namespace", "default", "Kubernetes namespace")
	runs := flag.Int("runs", 100, "Number of interleaved spin/runc runs")
	outPath := flag.String("out", "k3s_direct_timings.jsonl", "Output JSONL file")
	spinImage := flag.String("spin-image", "ttl.sh/hello-spin:24h", "Spin container image")
	runcImage := flag.String("runc-image", "docker.io/library/rust-native:latest", "Runc container image")
	useScheduler := flag.Bool("use-scheduler", false, "Let kube-scheduler place pods. Default pins pods via spec.nodeName exactly like the SmartBroker does")
	flag.Parse()

	kubeconfig := os.Getenv("KUBECONFIG")
	if kubeconfig == "" {
		kubeconfig = filepath.Join(homedir.HomeDir(), ".kube", "config")
	}
	cfg, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		panic(err)
	}
	// client-go defaults to QPS=5/Burst=10. The create/watch/delete/poll cycle per run
	// exhausts that bucket and the client-side throttling ends up inside the measurement.
	cfg.QPS = 500
	cfg.Burst = 1000

	clientset, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		panic(err)
	}

	nodeFor := map[string]string{}
	if !*useScheduler {
		for _, rt := range []string{"spin", "runc"} {
			n, err := pickNode(context.Background(), clientset, rt)
			if err != nil {
				panic(err)
			}
			nodeFor[rt] = n
			fmt.Printf("pinning %s pods to node %s (scheduler bypassed, same as SmartBroker)\n", rt, n)
		}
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
			rec, err := measurePod(context.Background(), clientset, httpClient, *namespace, rt, nodeFor[rt], *spinImage, *runcImage)
			if err != nil {
				fmt.Fprintf(os.Stderr, "run %d (%s) error: %v\n", i, rt, err)
				continue
			}
			_ = enc.Encode(rec)
			fmt.Printf("run=%d runtime=%s pod_ip_ms=%.3f ready_ms=%.3f runtime_init_ms=%.3f total_ms=%.3f\n",
				i, rec.Runtime, rec.PodIPMs, rec.ReadyMs, rec.RuntimeInitMs, rec.DurationMs)
		}
	}
}

// pickNode mirrors SmartBroker: first node advertising the runtime handler in status.runtimeHandlers.
func pickNode(ctx context.Context, cs *kubernetes.Clientset, runtimeName string) (string, error) {
	nodes, err := cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", err
	}
	for _, n := range nodes.Items {
		for _, h := range n.Status.RuntimeHandlers {
			if h.Name == runtimeName {
				return n.Name, nil
			}
		}
	}
	return "", fmt.Errorf("no node advertises runtime handler %q", runtimeName)
}

func measurePod(
	ctx context.Context,
	cs *kubernetes.Clientset,
	httpClient *http.Client,
	namespace, runtimeName, nodeName, spinImage, runcImage string,
) (BenchRecord, error) {
	podName := fmt.Sprintf("direct-%s-%d", runtimeName, time.Now().UnixNano())
	pod, port := buildPodSpec(podName, namespace, runtimeName, spinImage, runcImage)
	pod.Spec.NodeName = nodeName

	// The SmartBroker keeps a long-lived watch open, so open ours before the timer starts
	// instead of paying the watch handshake inside the measured window.
	watchCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	w, err := cs.CoreV1().Pods(namespace).Watch(watchCtx, metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("metadata.name", podName).String(),
	})
	if err != nil {
		return BenchRecord{}, err
	}
	defer w.Stop()

	tStart := time.Now()
	if _, err := cs.CoreV1().Pods(namespace).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		return BenchRecord{}, err
	}

	// Cleanup is outside the measured window, but must fully finish so the next run
	// does not overlap with sandbox/CNI teardown of this pod on the same kubelet.
	defer func() {
		grace := int64(0)
		_ = cs.CoreV1().Pods(namespace).Delete(context.Background(), podName, metav1.DeleteOptions{
			GracePeriodSeconds: &grace,
		})
		if err := waitForDeletion(context.Background(), cs, namespace, podName, 60*time.Second); err != nil {
			fmt.Fprintf(os.Stderr, "cleanup %s: %v\n", podName, err)
		}
	}()

	// Same readiness signal the SmartBroker waits on: Running + podIP + Ready=True.
	podIP, tPodIP, err := waitForReady(w)
	if err != nil {
		return BenchRecord{}, err
	}
	tReady := time.Now()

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
	tDone := time.Now()

	return BenchRecord{
		Timestamp:     time.Now().UTC().Format(time.RFC3339Nano),
		Method:        "GET",
		Path:          "/hello",
		BytesIn:       0,
		Runtime:       runtimeName,
		StartMode:     "cold",
		PodName:       podName,
		NodeName:      nodeName,
		Scheduled:     nodeName == "",
		Status:        status,
		PodIPMs:       ms(tPodIP.Sub(tStart)),
		ReadyMs:       ms(tReady.Sub(tStart)),
		RuntimeInitMs: ms(tDone.Sub(tPodIP)),
		DurationMs:    ms(tDone.Sub(tStart)),
	}, nil
}

func waitForReady(w watch.Interface) (string, time.Time, error) {
	var tPodIP time.Time
	for event := range w.ResultChan() {
		if event.Type == watch.Error {
			return "", tPodIP, fmt.Errorf("watch error: %v", event.Object)
		}
		pod, ok := event.Object.(*corev1.Pod)
		if !ok || pod.Status.PodIP == "" {
			continue
		}
		if tPodIP.IsZero() {
			tPodIP = time.Now()
		}
		if pod.Status.Phase == corev1.PodRunning && isPodReady(pod) {
			return pod.Status.PodIP, tPodIP, nil
		}
	}
	return "", tPodIP, errors.New("watch closed before pod became ready")
}

func isPodReady(pod *corev1.Pod) bool {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

func ms(d time.Duration) float64 {
	return float64(d.Microseconds()) / 1000.0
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
					Ports:           []corev1.ContainerPort{{ContainerPort: 80}},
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
				Ports:           []corev1.ContainerPort{{ContainerPort: 3000}},
			}},
		},
	}, 3000
}

func waitForDeletion(ctx context.Context, cs *kubernetes.Clientset, namespace, podName string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		_, err := cs.CoreV1().Pods(namespace).Get(ctx, podName, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("pod still present after %s", timeout)
}
