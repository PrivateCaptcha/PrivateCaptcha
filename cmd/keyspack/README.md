# Packing activation public keys for Docker releases

Pack the issuer's `public.keys` file into a fresh output directory. The Docker workflow expects gzip-compressed, base64-encoded parts. `-max-bytes` limits the final size of each part after both transformations.

```bash
parts=$(mktemp -d)
go run ./cmd/keyspack -mode write -compress -base64 -file /path/to/public.keys -max-bytes 48000 -out-dir "$parts"
```

Upload `part-01` as `ACTIVATION_KEYS_BASE64`. The Docker workflow also accepts `part-02` through `part-05` as `ACTIVATION_KEYS_BASE64_2` through `ACTIVATION_KEYS_BASE64_5`. Each secret is decoded into a separate `.keys` file.

Before running a release with this workflow, replace any uncompressed secret values with the new parts and clear any unused numbered secrets. Only pack public keys for the Docker workflow. Key IDs must be unique across all parts and both algorithms.

After updating the secrets, go to **Actions > Publish Docker image > Run workflow** and select `dry-run` (the default) on a trusted ref allowed by the `Docker release` environment. The job waits for any required reviewer approval and runs the same restore step and `TestActivationKeys` as publishing, without building or pushing images. The test cannot detect an omitted optional part. For manual publishing, select `publish` explicitly.

Omit `-max-bytes` and `-out-dir` to write a single blob to stdout. To unpack any one part:

```bash
go run ./cmd/keyspack -mode read -compress -base64 < "$parts/part-01"
```
