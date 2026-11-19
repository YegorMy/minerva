"""C8 parity oracle for a frozen matrix of normalized V2 float32 rows."""
import argparse
import numpy as np


def knn(vectors, k=15, block=1024):
    n = len(vectors)
    if not 0 < k < n:
        raise ValueError("expected fewer neighbors than rows")
    neighbors = np.empty((n, k), dtype=np.int32)
    weights = np.empty((n, k), dtype=np.float32)
    for start in range(0, n, block):
        end = min(n, start + block)
        scores = vectors[start:end] @ vectors.T
        scores[np.arange(end - start), np.arange(start, end)] = -np.inf
        cutoffs = np.partition(scores, n - k, axis=1)[:, n - k].copy()
        for i, (row, cutoff) in enumerate(zip(scores, cutoffs)):
            above = np.flatnonzero(row > cutoff)
            tied = np.flatnonzero(row == cutoff)  # ascending source row
            chosen = np.concatenate((above, tied[:k - len(above)]))
            neighbors[start + i] = chosen
            weights[start + i] = row[chosen]
    return neighbors, weights


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("vectors", help="little-endian float32 V2 matrix")
    parser.add_argument("dimensions", type=int)
    parser.add_argument("graph", help="output edges: uint32, uint32, float64 (little endian)")
    args = parser.parse_args()
    vectors = np.memmap(args.vectors, dtype="<f4", mode="r").reshape(-1, args.dimensions)
    neighbors, weights = knn(vectors)
    n = len(vectors)
    src = np.arange(n, dtype=np.int64)[:, None]
    ids = np.minimum(src, neighbors) * n + np.maximum(src, neighbors)
    keys, first = np.unique(ids, return_index=True)
    edges = np.empty(len(keys), dtype=[("u", "<u4"), ("v", "<u4"), ("w", "<f8")])
    edges["u"], edges["v"] = np.divmod(keys, n)
    edges["w"] = np.maximum(weights.ravel()[first], 1e-4)
    edges.tofile(args.graph)


if __name__ == "__main__":
    main()
