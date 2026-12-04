---
title: Configuration specifications
nav_order: 5
has_children: true
---

# Configuration specifications

Ignition accepts two config formats, and each has its own set of versioned specs:

- [Ignition specifications]({{ "/specs/" | relative_url }}) are the JSON spec versions Ignition implements, from v3.0.0 through the current experimental v3.7.0.
- [Butane specifications]({{ "/butane/specs/" | relative_url }}) are the per-variant YAML specs (`fcos`, `flatcar`, `openshift`, `r4e`, `fiot`). Each Butane variant/version targets a specific Ignition spec version; the mapping table on that page lists which one.

Every config must declare its spec version, and Ignition refuses configs written against a version newer than the binary implements. If you are unsure which version to target, use the latest stable one for your variant.
