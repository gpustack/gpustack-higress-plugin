"""Pack the published o200k_base.tiktoken ranks into a sorted lookup table."""
import base64
import hashlib
import pathlib
import struct
import sys

raw = pathlib.Path(sys.argv[1]).read_bytes()
if hashlib.sha256(raw).hexdigest() != "446a9538cb6c348e3516120d7c08b09f57c36495e2acfffe59a5bf8b0cfb1a2d":
    raise ValueError("unexpected o200k_base vocabulary")
entries = sorted((base64.b64decode(token), int(rank)) for token, rank in
                 (row.split() for row in raw.splitlines()))
with pathlib.Path(__file__).with_name("o200k.bin").open("wb") as output:
    offset = 8 * (len(entries) + 1)
    for token, rank in entries:
        output.write(struct.pack("<II", offset, rank))
        offset += len(token)
    output.write(struct.pack("<II", offset, 0))
    output.writelines(token for token, _ in entries)
