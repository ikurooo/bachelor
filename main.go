package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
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
	PodIPMs       float64 `json:"pod_ip_ms,omitempty"`
	ReadyMs       float64 `json:"ready_ms,omitempty"`
	RuntimeInitMs float64 `json:"runtime_init_ms,omitempty"`
	DurationMs    float64 `json:"duration_ms"`
}

const jwtSecret = "bachelor-benchmark-secret"

var token strin
var token string

func makeJWT(secret string, ttl time.Duration) string {
	enc := base64.RawURLEncoding
	header := enc.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	claims := enc.EncodeToString([]byte(fmt.Sprintf(
		`{"sub":"benchmark","name":"bachelor thesis","role":"user","exp":%d}`, time.Now().Add(ttl).Unix())))
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(header + "." + claims))
	return header + "." + claims + "." + enc.EncodeToString(mac.Sum(nil))
}

func main() {
	namespace := flag.String("namespace", "default", "Kubernetes namespace")
	mode := flag.String("mode", "cold", "cold: one new pod per run (pod-level cold start). warm: one long-lived pod per runtime, -requests direct requests against it")
	runs := flag.Int("runs", 100, "cold mode: number of interleaved spin/runc runs")
	requests := flag.Int("requests", 1000, "warm mode: requests per runtime")
	outPath := flag.String("out", "k3s_direct_timings.jsonl", "Output JSONL file")
	spinImage := flag.String("spin-image", "ttl.sh/hello-spin:24h", "Spin container image")
	runcImage := flag.String("runc-image", "docker.io/library/rust-native:latest", "Runc container image")
	useScheduler := flag.Bool("use-scheduler", false, "Let kube-scheduler place pods. Default pins pods via spec.nodeName exactly like the SmartBroker does")
	flag.Parse()

	token = makeJWT(jwtSecret, 24*time.Hour)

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

	httpClient := &http.Client{Timeout: 30 * time.Second}

	f, err := os.OpenFile(*outPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		panic(err)
	}
	defer f.Close()
	enc := json.NewEncoder(f)

	switch *mode {
	case "cold":
	case "warm":
		for _, rt := range []string{"spin", "runc"} {
			if err := runWarm(context.Background(), clientset, *namespace, rt, nodeFor[rt], *spinImage, *runcImage, *requests, enc); err != nil {
				fmt.Fprintf(os.Stderr, "warm %s error: %v\n", rt, err)
			}
		}
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown -mode %q (use cold or warm)\n", *mode)
		os.Exit(2)
	}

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
	defer deletePod(cs, namespace, podName)

	// Same readiness signal the SmartBroker waits on: Running + podIP + Ready=True.
	podIP, tPodIP, err := waitForReady(w)
	if err != nil {
		return BenchRecord{}, err
	}
	tReady := time.Now()

	targetURL := fmt.Sprintf("http://%s:%d/", podIP, port)
	status := 0
	for {
		status, err = postAndDrain(httpClient, targetURL)
		if err == nil && status == http.StatusOK {
			break
		}
		if time.Since(tStart) > 30*time.Second {
			return BenchRecord{}, fmt.Errorf("timeout waiting for %s", targetURL)
		}
		time.Sleep(2 * time.Millisecond)
	}
	tDone := time.Now()

	return BenchRecord{
		Timestamp:     time.Now().UTC().Format(time.RFC3339Nano),
		Method:        "POST",
		Path:          "/",
		BytesIn:       len(message),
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

func deletePod(cs *kubernetes.Clientset, namespace, podName string) {
	grace := int64(0)
	_ = cs.CoreV1().Pods(namespace).Delete(context.Background(), podName, metav1.DeleteOptions{
		GracePeriodSeconds: &grace,
	})
	if err := waitForDeletion(context.Background(), cs, namespace, podName, 60*time.Second); err != nil {
		fmt.Fprintf(os.Stderr, "cleanup %s: %v\n", podName, err)
	}
}

// runWarm starts one long-lived pod for the runtime and times individual requests sent
// directly to the pod IP (no proxy). For spin every request is a fresh Wasm instance inside
// the running host; for runc every request hits the same long-running process.
func runWarm(
	ctx context.Context,
	cs *kubernetes.Clientset,
	namespace, runtimeName, nodeName, spinImage, runcImage string,
	requests int,
	enc *json.Encoder,
) error {
	podName := fmt.Sprintf("direct-warm-%s-%d", runtimeName, time.Now().UnixNano())
	pod, port := buildPodSpec(podName, namespace, runtimeName, spinImage, runcImage)
	pod.Spec.NodeName = nodeName

	watchCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	w, err := cs.CoreV1().Pods(namespace).Watch(watchCtx, metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("metadata.name", podName).String(),
	})
	if err != nil {
		return err
	}
	defer w.Stop()

	if _, err := cs.CoreV1().Pods(namespace).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		return err
	}
	defer deletePod(cs, namespace, podName)

	podIP, _, err := waitForReady(w)
	if err != nil {
		return err
	}

	// Keep-alive client, so we time the request itself rather than TCP setup
	// (the proxy also reuses connections to warm pods).
	client := &http.Client{Timeout: 30 * time.Second}
	targetURL := fmt.Sprintf("http://%s:%d/", podIP, port)

	deadline := time.Now().Add(30 * time.Second)
	for {
		status, err := postAndDrain(client, targetURL)
		if err == nil && status == http.StatusOK {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("pod %s never answered on %s: status=%d err=%v", podName, targetURL, status, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	for range 20 {
		_, _ = postAndDrain(client, targetURL)
	}

	var total time.Duration
	ok := 0
	for i := 1; i <= requests; i++ {
		t := time.Now()
		status, err := postAndDrain(client, targetURL)
		d := time.Since(t)
		if err != nil {
			fmt.Fprintf(os.Stderr, "warm %s request %d: %v\n", runtimeName, i, err)
			continue
		}
		total += d
		ok++
		_ = enc.Encode(BenchRecord{
			Timestamp:  time.Now().UTC().Format(time.RFC3339Nano),
			Method:     "POST",
			Path:       "/",
			BytesIn:    len(message),
			Runtime:    runtimeName,
			StartMode:  "warm",
			PodName:    podName,
			NodeName:   nodeName,
			Scheduled:  nodeName == "",
			Status:     status,
			DurationMs: ms(d),
		})
	}
	if ok > 0 {
		fmt.Printf("warm runtime=%s requests=%d mean_ms=%.3f\n", runtimeName, ok, ms(total/time.Duration(ok)))
	}
	return nil
}

func getAndDrain(c *http.Client, u string) (int, error) {
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := c.Do(req)
	if err != nil {
		return 0, err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode, nil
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
