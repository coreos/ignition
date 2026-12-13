Support fetching Ignition configs and resources from OCI registries using
`oci://<registry>/<repository>[:tag][@sha256:…]` URLs, including OCI Image
Index resolution, per-registry plaintext HTTP for development, and selecting a
single layer from a multi-layer artifact with `?title=`, `?mediaType=`,
`?digest=`, or `?index=`.
