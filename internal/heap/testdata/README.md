The small C8 reference uses 256 synthetic 32-dimensional float32 vectors from
NumPy RandomState(8201).standard_normal((256, 32)), in little-endian row order.
Providers cycle a, b, c, d. Targets are 38, 17, 6 and 3. Project is zero for
every ninth row and otherwise 1 + (index of the maximum coordinate modulo 7).

reference.json was generated with c8_heap.py at SHA-256
c4a69a3cafa6cad9d549a206a9ea7eb0aaeca707119b08a0a9988e797ecf14a1,
NumPy 2.5.5, python-igraph 1.0.0 and leidenalg 0.12.0. The reference covariance
matrix uses the input width. The generator used the C8 V2, top-15, resolution
search and four-level contraction on these rows. Gold is the cluster of each
original point at each level. MINERVA_HEAP_PARITY_DIR can select a private
fixture with the same format for an offline measurement.
