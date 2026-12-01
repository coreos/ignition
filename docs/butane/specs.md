---
has_children: true
nav_order: 2
has_toc: false
title: Butane specifications
parent: Configuration specifications
---

# Butane specifications

Butane Configs must conform to a specific variant and version of the Butane schema, specified with the `variant` and `version` fields in the configuration.

Each variant/version corresponds to a specific Ignition spec version. Ignition 2.27.0 and later reads Butane configs directly, transpiling them at boot; the `butane` CLI is only needed for older Ignition versions, validation ahead of time, and configs that reference local files.

See the [Upgrading Configs]({{ "/butane/upgrading/" | relative_url }}) page for instructions to update a configuration to the latest specification.

## Stable specification versions

We recommend that you always use the latest **stable** specification for your operating system to benefit from new features and bug fixes. The following **stable** specification versions are currently supported in Butane:

- Fedora CoreOS (`fcos`)
  - [v1.7.0]({{ "/butane/config-fcos-v1_7/" | relative_url }})
  - [v1.6.0]({{ "/butane/config-fcos-v1_6/" | relative_url }})
  - [v1.5.0]({{ "/butane/config-fcos-v1_5/" | relative_url }})
  - [v1.4.0]({{ "/butane/config-fcos-v1_4/" | relative_url }})
  - [v1.3.0]({{ "/butane/config-fcos-v1_3/" | relative_url }})
  - [v1.2.0]({{ "/butane/config-fcos-v1_2/" | relative_url }})
  - [v1.1.0]({{ "/butane/config-fcos-v1_1/" | relative_url }})
  - [v1.0.0]({{ "/butane/config-fcos-v1_0/" | relative_url }})
- Flatcar (`flatcar`)
  - [v1.1.0]({{ "/butane/config-flatcar-v1_1/" | relative_url }})
  - [v1.0.0]({{ "/butane/config-flatcar-v1_0/" | relative_url }})
- OpenShift (`openshift`)
  - [v5.0.0]({{ "/butane/config-openshift-v5_0/" | relative_url }})
  - [v4.22.0]({{ "/butane/config-openshift-v4_22/" | relative_url }})
  - [v4.21.0]({{ "/butane/config-openshift-v4_21/" | relative_url }})
  - [v4.20.0]({{ "/butane/config-openshift-v4_20/" | relative_url }})
  - [v4.19.0]({{ "/butane/config-openshift-v4_19/" | relative_url }})
  - [v4.18.0]({{ "/butane/config-openshift-v4_18/" | relative_url }})
  - [v4.17.0]({{ "/butane/config-openshift-v4_17/" | relative_url }})
  - [v4.16.0]({{ "/butane/config-openshift-v4_16/" | relative_url }})
  - [v4.15.0]({{ "/butane/config-openshift-v4_15/" | relative_url }})
  - [v4.14.0]({{ "/butane/config-openshift-v4_14/" | relative_url }})
  - [v4.13.0]({{ "/butane/config-openshift-v4_13/" | relative_url }})
  - [v4.12.0]({{ "/butane/config-openshift-v4_12/" | relative_url }})
  - [v4.11.0]({{ "/butane/config-openshift-v4_11/" | relative_url }})
  - [v4.10.0]({{ "/butane/config-openshift-v4_10/" | relative_url }})
  - [v4.9.0]({{ "/butane/config-openshift-v4_9/" | relative_url }})
  - [v4.8.0]({{ "/butane/config-openshift-v4_8/" | relative_url }})
- RHEL for Edge (`r4e`)
  - [v1.1.0]({{ "/butane/config-r4e-v1_1/" | relative_url }})
  - [v1.0.0]({{ "/butane/config-r4e-v1_0/" | relative_url }})
- Fedora IoT (`fiot`)
  - [v1.0.0]({{ "/butane/config-fiot-v1_0/" | relative_url }})

## Experimental specification versions

Do not use **experimental** specifications for anything beyond **development and testing** as they are subject to change **without warning or announcement**. The following **experimental** specification versions are currently available in Butane:

- Fedora CoreOS (`fcos`)
  - [v1.8.0-experimental]({{ "/butane/config-fcos-v1_8-exp/" | relative_url }})
- Flatcar (`flatcar`)
  - [v1.2.0-experimental]({{ "/butane/config-flatcar-v1_2-exp/" | relative_url }})
- OpenShift (`openshift`)
  - [v5.1.0-experimental]({{ "/butane/config-openshift-v5_1-exp/" | relative_url }})
  - [v4.23.0-experimental]({{ "/butane/config-openshift-v4_23-exp/" | relative_url }})
- RHEL for Edge (`r4e`)
  - [v1.2.0-experimental]({{ "/butane/config-r4e-v1_2-exp/" | relative_url }})
- Fedora IoT (`fiot`)
  - [v1.1.0-experimental]({{ "/butane/config-fiot-v1_1-exp/" | relative_url }})

## Butane specifications and Ignition specifications

Each version of the Butane specification corresponds to a version of the Ignition specification:

| Butane variant | Butane spec         | Ignition spec      |
|----------------|---------------------|--------------------|
| `fcos`         | 1.0.0               | 3.0.0              |
| `fcos`         | 1.1.0               | 3.1.0              |
| `fcos`         | 1.2.0               | 3.2.0              |
| `fcos`         | 1.3.0               | 3.2.0              |
| `fcos`         | 1.4.0               | 3.3.0              |
| `fcos`         | 1.5.0               | 3.4.0              |
| `fcos`         | 1.6.0               | 3.5.0              |
| `fcos`         | 1.7.0               | 3.6.0              |
| `fcos`         | 1.8.0-experimental  | 3.7.0-experimental |
| `flatcar`      | 1.0.0               | 3.3.0              |
| `flatcar`      | 1.1.0               | 3.4.0              |
| `flatcar`      | 1.2.0-experimental  | 3.7.0-experimental |
| `openshift`    | 4.8.0               | 3.2.0              |
| `openshift`    | 4.9.0               | 3.2.0              |
| `openshift`    | 4.10.0              | 3.2.0              |
| `openshift`    | 4.11.0              | 3.2.0              |
| `openshift`    | 4.12.0              | 3.2.0              |
| `openshift`    | 4.13.0              | 3.2.0              |
| `openshift`    | 4.14.0              | 3.4.0              |
| `openshift`    | 4.15.0              | 3.4.0              |
| `openshift`    | 4.16.0              | 3.4.0              |
| `openshift`    | 4.17.0              | 3.4.0              |
| `openshift`    | 4.18.0              | 3.4.0              |
| `openshift`    | 4.19.0              | 3.5.0              |
| `openshift`    | 4.20.0              | 3.5.0              |
| `openshift`    | 4.21.0              | 3.5.0              |
| `openshift`    | 4.22.0              | 3.5.0              |
| `openshift`    | 4.23.0-experimental | 3.7.0-experimental |
| `openshift`    | 5.0.0               | 3.5.0              |
| `openshift`    | 5.1.0-experimental  | 3.7.0-experimental |
| `r4e`          | 1.0.0               | 3.3.0              |
| `r4e`          | 1.1.0               | 3.4.0              |
| `r4e`          | 1.2.0-experimental  | 3.7.0-experimental |
| `fiot`         | 1.0.0               | 3.4.0              |
| `fiot`         | 1.1.0-experimental  | 3.7.0-experimental |
