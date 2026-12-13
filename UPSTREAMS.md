# Upstream components

| Component | Source | Integration |
| --- | --- | --- |
| Pacoloco | https://github.com/anatol/pacoloco | Git submodule at `deps/pacoloco`; built from its pinned checkout |
| devpi-server + devpi-web | https://github.com/devpi/devpi | One Git submodule at `deps/devpi`; installed from `server/` and `web/` |
| apt-cacher-ng | https://salsa.debian.org/blade/apt-cacher-ng | Installed from Debian's maintained binary package; Debian's source VCS is Salsa |
| Custom OCI registry/cache | `OCI/` in this repository | Built into the unified Go gateway |
| Uploaded OCI image exporter | `OCI_puller.py` supplied separately | CLI archive exporter, not a network service |

GitHub-hosted components remain separate repositories. Their commit pointers are updated by Dependabot or with `git submodule update --remote --merge`; no upstream source tree is copied into this repository.
