#!/bin/bash

set -euo pipefail

printf '%s' "${ACTIVATION_KEYS_BASE64:?Set the first activation key part}" |
    go run ./cmd/keyspack -mode read -compress -base64 > pkg/license/public.keys

for part in 2 3 4 5; do
    name="ACTIVATION_KEYS_BASE64_${part}"
    data="${!name:-}"
    if [[ -n "$data" ]]; then
        printf '%s' "$data" |
            go run ./cmd/keyspack -mode read -compress -base64 > "pkg/license/public-${part}.keys"
    fi
done

ACTIVATION_KEYS_SOURCE_DIR="$PWD/pkg/license" go test ./pkg/license -run '^TestActivationKeys$' -count=1
