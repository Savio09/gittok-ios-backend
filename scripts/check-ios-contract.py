#!/usr/bin/env python3
"""Compare this backend candidate to an explicitly selected iOS fixture contract."""
import argparse
import hashlib
import json
from pathlib import Path

root = Path(__file__).resolve().parents[1]
parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument('--ios', type=Path, required=True)
args = parser.parse_args()
ios = args.ios.resolve()
contract = json.loads((ios / 'scripts/fixture-contract.json').read_text())
if contract.get('version') != 1:
    raise SystemExit('Unsupported or missing iOS fixture contract')
required = {str(p.relative_to(root)) for p in (root / 'internal/preview/testdata/g18').glob('*.json')}
required |= {str(p.relative_to(root)) for p in (root / 'internal/analysis/testdata/g17').glob('*.preview.json')}
required |= {str(p.relative_to(root)) for p in (root / 'internal/walkthrough/testdata/source-context').glob('*.json')}
seen = set()
for entry in contract['fixtures']:
    source = entry.get('backend_path')
    if source is None:
        continue  # Historical HTTP capture has no deterministic producer file.
    if source not in required or source in seen:
        raise SystemExit('Unexpected or duplicate backend fixture mapping')
    target = (ios / entry['path']).resolve()
    if not target.is_relative_to(ios / 'Tests/GitTokCoreTests/Fixtures'):
        raise SystemExit('Fixture path escapes the iOS fixture directory')
    payload = (root / source).read_bytes()
    client = target.read_bytes()
    if payload != client or hashlib.sha256(client).hexdigest() != entry['sha256']:
        raise SystemExit(f'Backend/iOS contract drift: {source}')
    seen.add(source)
if not required or seen != required:
    raise SystemExit('iOS contract does not cover all deterministic backend preview fixtures')
print(f'Compared {len(seen)} backend candidate fixtures against selected iOS checkout')
