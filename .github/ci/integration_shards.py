"""Schedule integration packages and verify the combined Actions artifacts."""
import argparse
from contextlib import ExitStack
import json
import os
from pathlib import Path
import re
import shutil
import subprocess

from go_tests import INTEGRATION_TOTAL as TOTAL
from go_tests import commands, list_tests, plan, require_counts, save_report, verify_run

WEIGHTS = Path(__file__).with_name('go-integration-weights.json')


def run_shard(report, output, backend, run_command):
    report.update(head=os.getenv('EXPECTED_HEAD_SHA'), run_id=os.getenv('GITHUB_RUN_ID'),
                  attempt=os.getenv('GITHUB_RUN_ATTEMPT'))
    history = json.loads(WEIGHTS.read_text())
    packages = sorted(subprocess.check_output(['go', 'list', '-tags=integration', './...'],
                                              cwd=backend, text=True).splitlines())
    shards = plan(packages, TOTAL, history)
    (output / 'shards.json').write_text(json.dumps({'packages': packages, 'shards': shards}, indent=2) + '\n')
    inventory = {}
    for part, units, command in commands(shards[report['shard']], history, 'integration'):
        report['runs'].append(dict(run_command(command, output, part), part=part))
        # Listing runs TestMain (including database setup). Do it once per split package.
        if units[0].endswith('#0'):
            package = units[0].split('#')[0]
            inventory[package] = list_tests(backend, package, 'integration')
    (output / 'inventory.json').write_text(json.dumps(inventory, indent=2) + '\n')


def verify(manifest, reports, inventory, history):
    shards = plan(manifest['packages'], TOTAL, history)
    if shards != manifest['shards'] or len(reports) != TOTAL:
        raise ValueError('inconsistent integration shard plan')
    split = set(history['focus_groups']).intersection(manifest['packages'])
    require_counts('split package inventories', inventory.keys(), split)
    all_top = []
    for index, report in enumerate(reports):
        wanted = list(commands(shards[index], history, 'integration'))
        require_counts(f'shard {index} commands', (r['part'] for r in report['runs']), (p for p, _, _ in wanted))
        for part, units, command in wanted:
            run = next(r for r in report['runs'] if r['part'] == part)
            if run['command'] != command:
                raise ValueError(f'shard {index} {part}: wrong command')
            all_top.extend(verify_run(run, units, history, inventory))
    require_counts('unique top-level tests', all_top, set(all_top))
    for package in split:
        require_counts(package, (test for pkg, test in all_top if pkg == package), inventory[package])
    return f'{len(manifest["packages"])} packages, {len(all_top)} unique top-level tests ({len(split)} split packages)'


def latest_shards(root, attempt):
    # A rerun of failed jobs keeps successful workers from a prior attempt of
    # this same workflow run. Never fall back from a newer, broken artifact.
    latest = {}
    for path in root.glob('go-integration-shard-*-*'):
        match = re.fullmatch(r'go-integration-shard-(0|[1-9][0-9]*)-([1-9][0-9]*)', path.name)
        if match:
            shard, n = map(int, match.groups())
            if shard < TOTAL and n <= attempt and (shard not in latest or n > latest[shard][0]):
                latest[shard] = (n, path)
    return latest


def merge(root, output, attempt, head, run_id):
    history = json.loads(WEIGHTS.read_text())
    output.mkdir(parents=True, exist_ok=True)
    latest = latest_shards(root, attempt)
    merged = {'suite': 'integration', 'shard': 0, 'total': 1, 'runs': [], 'shard_attempts': {}}
    manifest, reports, inventory, errors = None, [], {}, []
    with ExitStack() as stack:
        streams = {ext: stack.enter_context((output / ('integration.' + ext)).open('wb')) for ext in ('log', 'jsonl')}
        for shard in range(TOTAL):
            try:
                if shard not in latest:
                    raise ValueError('missing artifact')
                n, path = latest[shard]
                report = json.loads((path / 'timings.json').read_text())
                if (report['suite'], report['total'], report['shard'], report['attempt'], report['head'], report['run_id']) != (
                        'integration', TOTAL, shard, str(n), head, run_id):
                    raise ValueError('artifact run/SHA/attempt/shard mismatch')
                merged['shard_attempts'][shard] = n
                for run in report['runs']:
                    part = run['part']
                    if not re.fullmatch(r'packages|split-[0-9]+', part):
                        raise ValueError('unknown command part')
                    merged['runs'].append(dict(run, shard=shard))
                    for ext, stream in streams.items():
                        with (path / f'{part}.{ext}').open('rb') as source:
                            shutil.copyfileobj(source, stream)
                other = json.loads((path / 'shards.json').read_text())
                if manifest is None:
                    manifest = other
                    shutil.copyfile(path / 'shards.json', output / 'shards.json')
                elif manifest != other:
                    raise ValueError('workers discovered different packages or assignments')
                for package, names in json.loads((path / 'inventory.json').read_text()).items():
                    if package in inventory:
                        raise ValueError(f'duplicate inventory for {package}')
                    inventory[package] = names
                reports.append(report)
            except (KeyError, ValueError, OSError) as error:
                errors.append(f'shard {shard}: {error}')
    if not errors:
        try:
            merged['coverage'] = verify(manifest, reports, inventory, history)
        except (KeyError, ValueError) as error:
            errors.append(str(error))
    if errors:
        merged['coverage'] = 'FAILED: ' + '; '.join(errors)
    save_report(merged, output)
    print(merged['coverage'])
    return int(bool(errors))


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description='Verify and merge integration shard artifacts')
    parser.add_argument('--input', type=Path, required=True)
    parser.add_argument('--output', type=Path, required=True)
    args = parser.parse_args()
    raise SystemExit(merge(args.input, args.output, int(os.environ['GITHUB_RUN_ATTEMPT']),
                          os.environ['EXPECTED_HEAD_SHA'], os.environ['GITHUB_RUN_ID']))
