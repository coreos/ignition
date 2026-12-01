---
title: Getting started
nav_order: 2
has_children: true
---

# Getting started

Ignition reads exactly one config at first boot. The config can be written in either format:

- **Butane YAML** (recommended). It is far easier to write by hand, and since Ignition 2.27.0 it is accepted directly and transpiled at boot.
- **Ignition JSON**. The underlying format. Use it if you maintain existing configs or generate them from tooling.

Both guides start from a minimal config and show how to validate it before booting a machine:

- [Butane configs]({{ "/butane/getting-started/" | relative_url }}): the recommended path.
- [Ignition JSON configs]({{ "/getting-started/" | relative_url }}): the underlying format, for existing configs and generated ones.
