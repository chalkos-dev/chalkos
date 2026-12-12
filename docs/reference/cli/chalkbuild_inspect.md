---
title: "chalkbuild inspect"
description: "Report the image of an OCI image layout through its format"
---

# chalkbuild inspect

```sh
chalkbuild inspect <layout dir> [flags]
```

Reads the image of an OCI image layout, as chalkbuild oci, sign or pull --layout writes it,
through its format, and reports the format, the digest of the image's manifest, the manifests that
refer to it, such as a container image's contract, by digest and artifact type, and whether the
image boots under Secure Boot, which chalkbuild sign signs. It checks the layout as chalkbuild push
does and changes nothing. With --json it prints one JSON object:

  {"format": "container", "manifest": "sha256:…",
   "referrers": [{"digest": "sha256:…", "artifactType": "application/vnd.chalkos.image.contract.v1"}],
   "secureBoot": false}

A release script reads it to sign each image for Secure Boot only when secureBoot is true, and to
sign each referrer with cosign beside the image.

## Flags

| Flag | Type | Default | Description |
| --- | --- | --- | --- |
| `--json`{ #flag-json } | boolean | `false` | Print the report as one JSON object. |

## Examples

```sh
chalkbuild inspect oci/lab-container

# Sign every referrer of a pushed image with cosign.
for digest in $(chalkbuild inspect --json oci/lab-container | jq -r '.referrers[].digest'); do
  cosign sign --yes "ghcr.io/example/lab-container@$digest"
done
```

## See also

- [chalkbuild](chalkbuild.md): Prepare the images Nix builds for a chalkos cluster's nodes
