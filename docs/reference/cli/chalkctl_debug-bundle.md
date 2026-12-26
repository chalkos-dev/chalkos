---
title: "chalkctl debug-bundle"
description: "Collect the status, logs and network state of a node or of every node into an archive"
---

# chalkctl debug-bundle

```sh
chalkctl debug-bundle [<node>] [flags]
```

Collects what a bug report needs of a node, or without a node of every node of the cluster at
once, into one new .tar.gz file. For each node it holds:

  status.txt, status.json  what chalkctl status prints, with the versions of the config and the
                           images the node runs, ran before and has staged; of the comparison with
                           the cluster files, only what differs
  journal.log              the last entries of the boot's journal, --lines of them
  journal/&lt;unit>.log       the same of each unit that failed
  diagnostics/&lt;name>.txt   addresses, links, routes, routing rules, neighbours and the firewall,
                           and every other diagnostic a reader may run that needs no argument

bundle.json names the nodes that did not answer and what could not be read of the others, with the
reason. The command fails if it can read nothing from any node. nft-ruleset, the firewall, needs an
operator.

chalkctl puts no key, no Secret value and no config document into the archive. Apart from the
firewall it takes only what a reader may read, also with the secrets file. The archive does hold
addresses, host names and the journal as it is: it may quote config values, and a service that logs
a secret puts it there. Read the archive before you share it, and add the config documents that
concern the problem yourself, without Secret documents. See
[What to put in a bug report](../../operate/troubleshooting.md#what-to-put-in-a-bug-report).

The command needs a reader client file or the secrets file.

## Flags

| Flag | Type | Default | Description |
| --- | --- | --- | --- |
| `--address`{ #flag-address } | list of [NODE=]ADDR | each node's address in the cluster files | Address of a node's chalkd: ADDR for the one node the command reaches, or NODE=ADDR for any node, where ADDR is host or host:port; may be repeated. |
| `--client`{ #flag-client } | string | the context's credentials, unless --secrets is given | Client file to authenticate with instead of the secrets file. |
| `--cluster`{ #flag-cluster }, `-c` | string | the context's cluster unless --file is given, else the only one | Cluster to operate, of those the cluster files name. |
| `--file`{ #flag-file }, `-f` | string | the context's file, else chalkos.yaml in the current directory, when it exists | Cluster file, or a folder whose *.yaml and *.yml files are read in name order, without its subfolders; they name the clusters, their nodes, the nodes' addresses and config files. |
| `--identity`{ #flag-identity } | list of string | the identities SOPS finds | File holding an age identity to decrypt the secrets with; may be repeated. |
| `--lines`{ #flag-lines }, `-n` | uint32 | `5000` | How many of the boot's last entries to take of each journal, 0 for the whole boot. |
| `--out`{ #flag-out } | string | chalkos-debug-&lt;cluster>-&lt;time>.tar.gz in the current directory, with the node's name when one is given | New file to write the archive to. |
| `--secrets`{ #flag-secrets } | string | the context's secrets, else the spec.secrets.file.path of the command's Cluster | Secrets file path (.age, .enc.*, or plaintext), provider URI, or - for standard input. |

## Inherited flags

| Flag | Type | Default | Description |
| --- | --- | --- | --- |
| `--context`{ #flag-context } | string | $CHALKOSCONTEXT, else ./chalkos.yaml when it exists and is not the current context's, else the current context | Context to run the command with, of those chalkctl context list shows. |

## Examples

```sh
# Every node of the cluster.
chalkctl debug-bundle

# One node, with the whole journal of its boot.
chalkctl debug-bundle cp1 --lines 0 --out cp1.tar.gz
```

## See also

- [chalkctl](chalkctl.md): Install and operate chalkos clusters
