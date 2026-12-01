# BPE rank files

The vocabulary file for the one encoding the plugins compile in, downloaded
from OpenAI's public tiktoken release and gzip'd (`gzip -9 -n`, so a
re-download produces a byte-identical file):

| file | source | sha256 of the uncompressed file |
| --- | --- | --- |
| `o200k_base.tiktoken.gz` | `https://openaipublic.blob.core.windows.net/encodings/o200k_base.tiktoken` | `446a9538cb6c348e3516120d7c08b09f57c36495e2acfffe59a5bf8b0cfb1a2d` |

It is committed rather than fetched at build time so the Docker go-builder
stage needs no network beyond the Go proxy, and so a build is reproducible.
Only o200k_base is shipped on purpose: each further rank file is ~1-2 MB in
every plugin binary and ~12-24 MB of heap once loaded, and the served models
have their own vocabularies anyway -- the per-deployment ratio is what
reconciles the count, not a closer OpenAI vocabulary.

Licensing: the rank files are published as part of
[openai/tiktoken](https://github.com/openai/tiktoken) under the MIT license
(`LICENSE.openai-tiktoken`); the Go implementation they feed is
[pkoukk/tiktoken-go](https://github.com/pkoukk/tiktoken-go), also MIT (`../LICENSE`).
