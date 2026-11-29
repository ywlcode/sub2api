"""Schedule integration packages and verify the combined Actions artifacts."""
import argparse
from collections import Counter
from contextlib import ExitStack
import json
import os
from pathlib import Path
import re
import shutil
import subprocess

from go_tests import partition, save_report

TOTAL = 3
WEIGHTS = Path(__file__).with_name('go-integration-weights.json')
GO_TEST = ['go', 'test', '-json', '-count=1', '-tags=integration', '-timeout=30m']


def plan(packages, history):
    if not packages or len(set(packages)) != len(packages):
        raise ValueError('go list must return distinct, nonempty packages')
    repo = history['split_package']
    weights = dict(history['package_seconds'])
    units = list(packages)
    if repo in units:
        top = history['top_level_seconds']
        focus = sum(history['focus_seconds'].values())
        setup = max(0, weights[repo] - top)
        units.remove(repo)
        for part, seconds in [('focus', focus), ('rest', top - focus)]:
            units.append(repo + '#' + part)
            weights[units[-1]] = setup + seconds
    # No-test packages still compile. Zero times would all pile on the lightest
    # runner; spread them by package count without disturbing the measured load.
    zero = sorted(u for u in units if weights.get(u) == 0)
    shards = partition([u for u in units if weights.get(u) != 0], TOTAL, weights)
    for unit in zero:
        min(shards, key=len).append(unit)
    return [sorted(shard) for shard in shards]


def commands(units, history):
    whole = sorted(u for u in units if '#' not in u)
    if whole:
        yield 'packages', whole, [*GO_TEST, *whole]
    repo = history['split_package']
    names = sorted(history['focus_seconds'])
    if not names or not all(name.isidentifier() for name in names):
        raise ValueError('expected Go top-level test identifiers')
    # Match only the top level; Go keeps the selected test's entire subtest tree.
    pattern = '^(' + '|'.join(names) + ')$'
    for part, flag in [('focus', '-run'), ('rest', '-skip')]:
        if repo + '#' + part in units:
            yield part, [repo], [*GO_TEST, flag, pattern, repo]


def repository_tests(backend, package):
    # Use Go's registered tests (including external tests, fuzz seeds and examples).
    # TestMain runs here too. An early exit that silently lists nothing is a failure.
    raw = subprocess.check_output([*GO_TEST, '-list', '^(Test|Fuzz|Example)', package],
                                  cwd=backend, text=True)
    names = []
    for line in raw.splitlines():
        event = json.loads(line)
        name = event.get('Output', '').strip()
        if (event.get('Package') == package and event.get('Action') == 'output'
                and name.startswith(('Test', 'Fuzz', 'Example')) and name.isidentifier()):
            names.append(name)
    if not names or len(set(names)) != len(names):
        raise ValueError('missing or duplicate tests in Go repository inventory')
    return sorted(names)


def run_shard(report, output, backend, run_command):
    report.update(head=os.getenv('EXPECTED_HEAD_SHA'), run_id=os.getenv('GITHUB_RUN_ID'),
                  attempt=os.getenv('GITHUB_RUN_ATTEMPT'))
    history = json.loads(WEIGHTS.read_text())
    packages = sorted(subprocess.check_output(['go', 'list', '-tags=integration', './...'],
                                              cwd=backend, text=True).splitlines())
    shards = plan(packages, history)
    (output / 'shards.json').write_text(json.dumps({'packages': packages, 'shards': shards}, indent=2) + '\n')
    for part, _, command in commands(shards[report['shard']], history):
        report['runs'].append(dict(run_command(command, output, part), part=part))
        if part == 'focus':
            names = repository_tests(backend, history['split_package'])
            (output / 'repository-tests.json').write_text(json.dumps(names, indent=2) + '\n')


def require_counts(label, actual, expected):
    a, e = Counter(actual), Counter(expected)
    if a != e:
        raise ValueError(f'{label}: missing={list((e-a).elements())[:5]}, extra={list((a-e).elements())[:5]}')


def verify(manifest, reports, inventory, history):
    shards = plan(manifest['packages'], history)
    if shards != manifest['shards'] or len(reports) != TOTAL:
        raise ValueError('inconsistent integration shard plan')
    repo = history['split_package']
    observed_packages, repo_tests, all_top = [], [], []
    for index, report in enumerate(reports):
        wanted = list(commands(shards[index], history))
        require_counts(f'shard {index} commands', (r['part'] for r in report['runs']), (p for p, _, _ in wanted))
        for part, packages, command in wanted:
            run = next(r for r in report['runs'] if r['part'] == part)
            events = run['events']
            if run['command'] != command or run['exit_code'] or any(e['Action'] == 'fail' for e in events):
                raise ValueError(f'shard {index} {part}: wrong command or failed tests')
            package_events = [e['Package'] for e in events if 'Test' not in e and e['Action'] in ('skip', 'pass')]
            require_counts(f'shard {index} {part} packages', package_events, packages)
            observed_packages.extend(package_events)
            for e in events:
                if 'Test' not in e or '/' in e['Test']:
                    continue
                name = e['Test']
                all_top.append((e['Package'], name))
                if part != 'packages':
                    if e['Package'] != repo or (name in history['focus_seconds']) != (part == 'focus'):
                        raise ValueError(f'{name} executed on wrong repository shard')
                    repo_tests.append(name)
    split = repo in manifest['packages']
    require_counts('go list packages', observed_packages, manifest['packages'] + ([repo] if split else []))
    if split and not inventory:
        raise ValueError('missing Go repository test inventory')
    require_counts('repository top-level tests', repo_tests, inventory)
    require_counts('unique top-level tests', all_top, set(all_top))
    return f'{len(manifest["packages"])} packages, {len(all_top)} unique top-level tests ({len(repo_tests)} in repository)'


def latest_shards(root, attempt):
    # A rerun of failed jobs keeps successful workers from a prior attempt of
    # this same workflow run. Never fall back from a newer, broken artifact.
    latest = {}
    for path in root.glob('go-integration-shard-*-*'):
        match = re.fullmatch(r'go-integration-shard-([0-2])-([1-9][0-9]*)', path.name)
        if match:
            shard, n = map(int, match.groups())
            if n <= attempt and (shard not in latest or n > latest[shard][0]):
                latest[shard] = (n, path)
    return latest


def merge(root, output, attempt, head, run_id):
    history = json.loads(WEIGHTS.read_text())
    output.mkdir(parents=True, exist_ok=True)
    latest = latest_shards(root, attempt)
    merged = {'suite': 'integration', 'shard': 0, 'total': 1, 'runs': [], 'shard_attempts': {}}
    manifest, reports, inventory, errors = None, [], [], []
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
                    if part not in ('packages', 'focus', 'rest'):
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
                if (path / 'repository-tests.json').exists():
                    inventory.extend(json.loads((path / 'repository-tests.json').read_text()))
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
