# Attestation fixture

Public data of the flux-diff release v0.3.0, used to test the provenance check
of `action.yml` with the real GitHub CLI, without network or token.

| File | Content |
|---|---|
| `checksums.txt` | release asset; stands in for the archive because it is small and covered by the same attestation |
| `bundle.jsonl` | the attestation, from `https://api.github.com/repos/JtheGunner/flux-diff-action/attestations/sha256:<digest>` (`.attestations[].bundle`) |
| `trusted-root.jsonl` | output of `gh attestation trusted-root` |
