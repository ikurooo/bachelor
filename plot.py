import json
import matplotlib.pyplot as plt
import numpy as np
import argparse


def load_durations(log_path: str, runtime: str, start_mode: str | None = None) -> np.ndarray:
    values: list[float] = []
    with open(log_path, "r", encoding="utf-8") as f:
        for line in f:
            line = line.strip()
            if not line:
                continue
            row = json.loads(line)
            if row.get("runtime") != runtime:
                continue
            if start_mode is not None and row.get("start_mode") != start_mode:
                continue
            if row.get("status", 200) != 200:
                continue
            if "duration_ms" in row:
                values.append(float(row["duration_ms"]))
    return np.array(values, dtype=np.float64)


def summarize(arr: np.ndarray) -> dict[str, float]:
    return {
        "count": float(arr.size),
        "mean": float(np.mean(arr)),
        "median": float(np.median(arr)),
        "std": float(np.std(arr, ddof=1)) if arr.size > 1 else 0.0,
        "p95": float(np.percentile(arr, 95)),
        "min": float(np.min(arr)),
        "max": float(np.max(arr)),
    }


def main() -> None:
    parser = argparse.ArgumentParser(description="Compare spin vs runc durations from a JSONL log")
    parser.add_argument("log_path")
    parser.add_argument("--mode", choices=["cold", "warm"], default=None,
                        help="Only rows with this start_mode (default: all). Proxy logs: spin is always warm, runc cold")
    parser.add_argument("--out", default="timing_comparison.png")
    args = parser.parse_args()
    log_path = args.log_path
    mode_filter: str | None = args.mode

    spin = load_durations(log_path, "spin", start_mode=mode_filter)
    runc = load_durations(log_path, "runc", start_mode=mode_filter)

    if spin.size == 0 or runc.size == 0:
        raise SystemExit(f"Need data for both spin ({spin.size}) and runc ({runc.size}) in {log_path}")

    s_stats = summarize(spin)
    r_stats = summarize(runc)

    label_mode = mode_filter or "all"
    print(f"=== Timing Summary ({label_mode}) [ms] ===")
    print(f"{'Metric':<10} {'spin':>10} {'runc':>10} {'spin - runc':>14} {'runc - spin':>14}")
    for key in ["count", "mean", "median", "std", "p95", "min", "max"]:
        sv = s_stats[key]
        rv = r_stats[key]
        diff_sr = sv - rv
        diff_rs = rv - sv
        print(f"{key:<10} {sv:>10.3f} {rv:>10.3f} {diff_sr:>+14.3f} {diff_rs:>+14.3f}")

    # Two side-by-side graphs
    fig, (ax1, ax2) = plt.subplots(1, 2, figsize=(12, 5))

    # Graph 1: Per-run duration trajectory
    ax1.plot(np.arange(1, spin.size + 1), spin, marker="o", label="spin")
    ax1.plot(np.arange(1, runc.size + 1), runc, marker="s", label="runc")
    ax1.axhline(s_stats["mean"], linestyle="--", alpha=0.7, label=f"spin mean ({s_stats['mean']:.1f}ms)")
    ax1.axhline(r_stats["mean"], linestyle=":", alpha=0.7, label=f"runc mean ({r_stats['mean']:.1f}ms)")
    ax1.set_title(f"Per-Run Duration ({label_mode})")
    ax1.set_xlabel("Run #")
    ax1.set_ylabel("Duration (ms)")
    ax1.legend()
    ax1.grid(True, alpha=0.3)

    # Graph 2: Distribution comparison (box plot)
    ax2.boxplot([spin, runc], tick_labels=["spin", "runc"], showmeans=True)
    ax2.set_title(f"Distribution Comparison ({label_mode})")
    ax2.set_ylabel("Duration (ms)")
    ax2.grid(True, alpha=0.3)

    plt.tight_layout()
    plt.savefig(args.out, dpi=150)
    plt.show()


if __name__ == "__main__":
    main()