# Packing activation public keys for Docker releases

Pack the issuer's `public.keys` file into a fresh output directory. Set
`-max-bytes` to the desired limit per GitHub secret; it counts the encoded bytes
when `-base64` is set.

```bash
parts=$(mktemp -d)
go run ./cmd/keyspack -mode write -base64 -file /path/to/public.keys \
  -max-bytes 48000 -out-dir "$parts"
```

Upload `part-01` as `ACTIVATION_KEYS_BASE64`. The Docker workflow also accepts
`part-02` through `part-05` as `ACTIVATION_KEYS_BASE64_2` through
`ACTIVATION_KEYS_BASE64_5`. Each secret is decoded into a separate `.keys` file.
Upload every part and clear any unused numbered secrets when replacing a set.
Only pack public keys for the Docker workflow. Key IDs must be unique across
all parts and both algorithms.

The original single-secret format still works. Omit `-max-bytes` and `-out-dir`
to write a single blob to stdout. To unpack any one blob:

```bash
go run ./cmd/keyspack -mode read -base64 < "$parts/part-01"
```
