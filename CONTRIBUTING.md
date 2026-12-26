# Contributing to remotekit

remotekit is Apache-2.0 and open to contributions. Its licence is permissive
in both directions, which is the point: it is the shared core beneath an
AGPL-3.0 project ([Chirp](https://github.com/chirp-remote/chirp)) and a proprietary
one (Barahn), and neither could build on it otherwise.

## Contributor License Agreement

All contributors agree to this CLA before a pull request is merged. The terms
are identical across the three Fabrintek repositories, so a contributor agrees
once.

1. **Definitions**
   - *"You"* (or *"Contributor"*) means the copyright owner or legal entity
     authorized by the copyright owner submitting the Contribution.
   - *"Contribution"* means any source code, documentation, art assets, or
     other materials submitted via Git commit, pull request, or issue tracker
     to the project.
2. **Grant of Copyright License**: You hereby grant to the project maintainer
   (**Fabrintek Engenharia Digital Ltda**) a perpetual, worldwide,
   non-exclusive, no-charge, royalty-free, irrevocable copyright license to
   reproduce, prepare derivative works of, publicly display, publicly perform,
   sublicense, and distribute your Contributions and such derivative works.
3. **Grant of Patent License**: You hereby grant a perpetual, worldwide,
   non-exclusive, no-charge, royalty-free, irrevocable patent license to make,
   have made, use, offer to sell, sell, import, and otherwise transfer the
   Work, where such license applies only to those patent claims licensable by
   You that are necessarily infringed by Your Contribution(s).
4. **Originality & Authority**: You represent that each of Your Contributions
   is your original creation, and that you have the full legal right to grant
   the licenses set forth above. If your employer has rights to intellectual
   property that includes your Contributions, you represent that you have
   received permission to make Contributions on behalf of that employer.
5. **Open Source Commitment**: Contributions to remotekit are published under
   the **Apache License 2.0**. Fabrintek commits to keeping remotekit
   available under that licence or a compatible open-source successor.
6. **Dependency Direction**: Dependencies point inwards only. remotekit
   depends on neither of the others; Chirp may depend on remotekit; the Barahn
   platform may depend on both. A change that needs the arrow reversed is a
   design problem, not a licensing exception.

Clauses 2 and 3 largely restate what Apache-2.0 section 5 already provides for
inbound contributions. They are stated explicitly anyway, so that the same CLA
text can be used across all three repositories, where it is doing more work.

### Sign-off is required, and is not the CLA

Every commit must carry a `Signed-off-by` trailer:

```bash
git commit -s -m "fix(screen): release the shm segment on capture error"
```

That trailer is the [Developer Certificate of
Origin](https://developercertificate.org/): it certifies where the code came
from and that you have the right to submit it. It is not itself agreement to
the copyright and patent grants above. CI enforces the sign-off; the CLA is
agreed by opening a pull request against a repository that states these terms.

## Third-party code

remotekit distributes third-party code — notably the VP8 encoder in
`screen/codec/vp8`, a derivative of
[opd-ai/vp8](https://github.com/opd-ai/vp8) under the MIT Licence. That
attribution is recorded in [NOTICE](NOTICE) and the upstream text is retained
in `screen/codec/vp8/LICENSE.upstream`.

Apache-2.0 section 4(d) makes the NOTICE file binding on anyone redistributing
remotekit, so entries must not be removed. If you vendor further third-party
code, add its attribution to NOTICE in the same commit, and keep its licence
text next to the code.

Dependencies must carry one of these licences: MIT, BSD-2-Clause,
BSD-3-Clause, ISC, Apache-2.0, Zlib, or MPL-2.0. CI checks every module against
exactly that list, per OS. A strong-copyleft dependency (GPL, LGPL, AGPL) would
make remotekit unusable by one or both of the projects it exists to serve, which
defeats its purpose.

**MPL-2.0 is accepted, with its obligations understood.** It is here for
`github.com/hashicorp/yamux`, which `tunnel` multiplexes over. MPL-2.0 is
file-level copyleft, which is why it can sit beside Apache-2.0, AGPL and
proprietary code alike. What it asks:

- Its own files stay under MPL-2.0. A change to an MPL-covered file must be
  released under MPL-2.0; code around it is not affected.
- Whoever distributes a binary containing it must make the source of the
  MPL-covered files available and tell recipients how to get it (MPL-2.0 §3.2).
  That falls on the products that ship binaries — Chirp and the Barahn platform
  — not on this source library, but they inherit it only if they import
  `tunnel`: no other package here pulls yamux in.
- Its licence notices must not be removed.

Adding another MPL-2.0 dependency is allowed by the list, but should be
deliberate: each one extends the obligations above.

## Language

Code, comments, docs, commits, issues and pull requests are written in English.

## Issue and pull request titles

Every title follows `type(scope): description`. The scope is optional, in lower
case, and names the area touched. Add `!` before the colon for a breaking change.

| Type | For |
| --- | --- |
| `feat` | a new capability, or a request for one |
| `bug` | a defect report; issues only |
| `fix` | the correction of a defect; pull requests |
| `docs` | documentation; `docs(decision)` for a decision to be made |
| `refactor` | a code change with no change in behaviour |
| `perf` | a performance improvement |
| `test` | tests only |
| `build` | the build, packaging and dependencies (`build(deps)`) |
| `ci` | workflows and their actions (`ci(deps)`) |
| `style` | formatting only |
| `chore` | maintenance that fits none of the above |
| `revert` | the undoing of an earlier change |

The `PR title` check validates pull requests. Issues are not checked, so choose
the type when opening one.

## Branch management and cleanup

remotekit follows trunk-based development: `main` is the trunk and the default
branch. Branch off `main`, target `main` with the pull request, and release by
tagging `main`. [docs/branching.md](docs/branching.md) has the rules.

- **Automated branch deletion on merge:** GitHub is configured to automatically
  delete head branches upon merge (`delete_branch_on_merge`). A workflow
  ([.github/workflows/cleanup-branches.yml](.github/workflows/cleanup-branches.yml))
  also cleans up merged branches on PR close and performs scheduled weekly sweeps.
- **Local and remote cleanup script:** Contributors and maintainers can clean
  up obsolete local branches (merged or tracking deleted `[gone]` remotes) and
  merged remote branches using:

```bash
# Preview what would be cleaned without modifying anything:
./scripts/cleanup-branches.sh --all --dry-run

# Clean stale local branches:
./scripts/cleanup-branches.sh --local

# Clean merged remote branches on origin:
./scripts/cleanup-branches.sh --remote
```

## What is published

remotekit's source, its documentation, its releases and their notes are public,
and so is the design discussed in issues and pull requests.

How it is tested inside a product is not public. End-to-end runs, measurements
of real networks, and the machines, addresses, providers and logs a test used
stay private. They describe someone's network more than they describe
remotekit. The licence does not ask for them either: Apache-2.0 is about the
code.

So a public issue carries what someone else needs to reproduce the problem: the
version or commit, the operating system and display server, the steps, and what
happened and what was expected. Leave out IP addresses, the names of internet
providers, hostnames and network captures. If a problem only shows on a
particular network, say what kind of network it is ("a symmetric NAT", "a
mobile network behind CGNAT"), not whose.

## Reporting security vulnerabilities

Do **not** open a public issue for a security-sensitive bug. Email
[security@fabrintek.com.br](mailto:security@fabrintek.com.br). What is in scope, what to
expect and what the pipeline enforces are in [SECURITY.md](SECURITY.md) and
[docs/devsecops.md](docs/devsecops.md).
