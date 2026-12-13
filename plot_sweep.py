import argparse
import json
from collections import defaultdict

import matplotlib.pyplot as plt
import numpy as np


def load(log_path: str) -> dict[str, dict[int, list[float]]]:
    """runtime -> payload size in MiB -> durations (ms), successful requests only."""
    data: dict[str, dict[int, list[float]]] = defaultdict(lambda: defaultdict(list))
    with open(log_path, "r", encoding="utf-8") as f:
        for line in f:
            line = line.strip()
            if not line:
                continue
            row = json.loads(line)
            if row.get("status") != 200:
                continue
            size_mib = int(row.get("bytes_in", 0)) >> 20
            data[row["runtime"]][size_mib].append(float(row["duration_ms"]))
    return data


def main() -> None:
    parser = argparse.ArgumentParser(description="Median latency vs payload size, spin vs runc")
    parser.add_argument("log_path")
    parser.add_argument("--out", default="payload_sweep.png")
    args = parser.parse_args()

    data = load(args.log_path)
    if "spin" not in data or "runc" not in data:
        raise SystemExit(f"Need both spin and runc rows in {args.log_path}, found: {sorted(data)}")

    sizes = sorted(set(data["spin"]) & set(data["runc"]))
    spin_med = np.array([np.median(data["spin"][s]) for s in sizes])
    runc_med = np.array([np.median(data["runc"][s]) for s in sizes])

    print(f"{'MiB':>5} {'spin p50':>10} {'runc p50':>10} {'n spin':>7} {'n runc':>7}")
    for s, sm, rm in zip(sizes, spin_med, runc_med):
        print(f"{s:>5} {sm:>10.1f} {rm:>10.1f} {len(data['spin'][s]):>7} {len(data['runc'][s]):>7}")

    crossover = next((s for s, sm, rm in zip(sizes, spin_med, runc_med) if sm >= rm), None)
    if crossover is None:
        print("No crossover: spin is faster at every measured size")
    else:
        print(f"Crossover: spin median >= runc median from {crossover} MiB")

    plt.figure(figsize=(8, 5))
    plt.plot(sizes, spin_med, marker="o", label="spin (warm host, fresh instance)")
    plt.plot(sizes, runc_med, marker="s", label="runc")
    if crossover is not None:
        plt.axvline(crossover, linestyle="--", alpha=0.6, label=f"crossover ({crossover} MiB)")
    plt.xlabel("Payload size (MiB)")
    plt.ylabel("Median request duration (ms)")
    plt.title("Latency vs payload size")
    plt.grid(True, alpha=0.3)
    plt.legend()
    plt.tight_layout()
    plt.savefig(args.out, dpi=150)
    plt.show()


if __name__ == "__main__":
    main()
