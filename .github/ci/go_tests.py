"""Run complete Go suites with deterministic package shards and timing artifacts."""
import argparse
from collections import Counter
import json
import os
from pathlib import Path
import subprocess
import time

ROOT = Path(__file__).resolve().parents[2]
UNIT_WEIGHTS = Path(__file__).with_name('go-test-weights.json')
BACKEND = ROOT / 'backend'
UNIT_TOTAL = 5
INTEGRATION_TOTAL = 10
GO_TEST = {
    'unit': ['go', 'test', '-json', '-tags=unit'],
    'integration': ['go', 'test', '-json', '-count=1', '-tags=integration', '-timeout=30m'],
}


def partition(packages, total, weights):
    """Largest observed packages first; new packages get a nonzero default weight."""
    if total < 1 or len(packages) != len(set(packages)):
        raise ValueError('invalid shard count or duplicate packages')
    shards = [[] for _ in range(total)]
    loads = [0.0] * total
    for package in sorted(packages, key=lambda p: (-weights.get(p, 1.0), p)):
        index = min(range(total), key=lambda i: (loads[i], i))
        shards[index].append(package)
        loads[index] += weights.get(package, 1.0)
    return [sorted(shard) for shard in shards]


def plan(packages, total, history):
    if not packages or len(set(packages)) != len(packages):
        raise ValueError('go list must return distinct, nonempty packages')
    weights = dict(history['unit_seconds'] if 'unit_seconds' in history else history['package_seconds'])
    units = list(packages)
    for package, groups in history['focus_groups'].items():
        if package not in packages:
            continue
        names = [name for group in groups for name in group]
        if (not groups or not all(groups) or len(set(names)) != len(names)
                or not all(name.isidentifier() for name in names)):
            raise ValueError(f'{package}: invalid or overlapping test groups')
        units.remove(package)
        remaining = weights[package]
        for index, group in enumerate(groups):
            unit = f'{package}#{index}'
            units.append(unit)
            weights[unit] = sum(group.values())
            remaining -= weights[unit]
        units.append(package + '#rest')
        weights[package + '#rest'] = max(0, remaining)

    # Zero-time packages still compile. Distribute them by count.
    shards = partition([u for u in units if weights.get(u) != 0], total, weights)
    for unit in sorted(u for u in units if weights.get(u) == 0):
        min(shards, key=len).append(unit)
    return [sorted(shard) for shard in shards]


def selection(unit, history):
    package, part = unit.split('#')
    groups = history['focus_groups'][package]
    if part == 'rest':
        return '-skip', {name for group in groups for name in group}
    return '-run', set(groups[int(part)])


def commands(units, history, suite):
    whole = sorted(u for u in units if '#' not in u)
    if whole:
        if suite == 'unit':
            command = ['make', 'test-unit-packages', 'TEST_FLAGS=-json', 'TEST_PACKAGES=' + ' '.join(whole)]
        else:
            command = [*GO_TEST[suite], *whole]
        yield 'packages', whole, command
    for index, unit in enumerate(sorted(u for u in units if '#' in u)):
        flag, names = selection(unit, history)
        # An exact, top-level match keeps children with their parent. The
        # complement automatically includes every new or renamed test.
        pattern = '^(' + '|'.join(sorted(names)) + ')$'
        yield f'split-{index}', [unit], [*GO_TEST[suite], flag, pattern, unit.split('#')[0]]


def list_tests(backend, package, suite):
    raw = subprocess.check_output([*GO_TEST[suite], '-list', '^(Test|Fuzz|Example)', package],
                                  cwd=backend, text=True)
    names = []
    for line in raw.splitlines():
        event = json.loads(line)
        name = event.get('Output', '').strip()
        if (event.get('Package') == package and event.get('Action') == 'output'
                and name.startswith(('Test', 'Fuzz', 'Example')) and name.isidentifier()):
            names.append(name)
    if not names or len(set(names)) != len(names):
        raise ValueError(f'{package}: missing or duplicate Go test inventory')
    return sorted(names)


def require_counts(label, actual, expected):
    a, e = Counter(actual), Counter(expected)
    if a != e:
        raise ValueError(f'{label}: missing={list((e-a).elements())[:5]}, extra={list((a-e).elements())[:5]}')


def verify_run(run, units, history, inventory):
    events = run['events']
    if run['exit_code'] or any(e['Action'] == 'fail' for e in events):
        raise ValueError(f"{run['part']}: failed tests")
    packages = [u.split('#')[0] for u in units]
    completed = [e['Package'] for e in events if 'Test' not in e and e['Action'] in ('pass', 'skip')]
    require_counts('package results', completed, packages)
    top = [(e['Package'], e['Test']) for e in events if 'Test' in e and '/' not in e['Test']]
    require_counts('unique top-level tests', top, set(top))
    if '#' in units[0]:
        package = packages[0]
        names = inventory.get(package)
        if not names or len(set(names)) != len(names):
            raise ValueError(f'{package}: missing or duplicate Go test inventory')
        flag, selected = selection(units[0], history)
        expected = [(package, name) for name in names if (name in selected) == (flag == '-run')]
        require_counts(units[0], top, expected)
    return top


def run_unit(report, output):
    packages = sorted(subprocess.check_output(['go', 'list', '-tags=unit', './...'], cwd=BACKEND, text=True).splitlines())
    history = json.loads(UNIT_WEIGHTS.read_text())
    if report['total'] == 1:
        history['focus_groups'] = {}
    shards = plan(packages, report['total'], history)
    (output / 'shards.json').write_text(json.dumps(shards, indent=2) + '\n')
    # The collection engine is a nested module outside ./... .
    if report['shard'] == 0:
        report['runs'].append(run_command(['make', 'test-collection', 'TEST_FLAGS=-json'], output, 'collection'))
    inventory = {}
    for part, units, command in commands(shards[report['shard']], history, 'unit'):
        run = dict(run_command(command, output, part), part=part)
        report['runs'].append(run)
        if run['exit_code']:
            continue
        if '#' in units[0]:
            package = units[0].split('#')[0]
            inventory[package] = list_tests(BACKEND, package, 'unit')
        verify_run(run, units, history, inventory)
    (output / 'unit-tests.json').write_text(json.dumps(inventory, indent=2) + '\n')


def collect(stream, events, log):
    """Stream output without retaining test logs in memory; preserve raw JSON."""
    terminals = []
    for line in stream:
        try:
            event = json.loads(line)
        except json.JSONDecodeError:
            print(line, end='', flush=True)
            log.write(line)
            continue
        events.write(line)
        output = event.get('Output', '')
        if output:
            print(output, end='', flush=True)
            log.write(output)
        if event.get('Action') in ('pass', 'fail', 'skip'):
            terminals.append({key: event[key] for key in
                              ('Package', 'Test', 'Action', 'Elapsed') if key in event})
    return terminals


def run_command(command, output, name):
    started = time.monotonic()
    print('+ ' + ' '.join(command), flush=True)
    with (output / f'{name}.jsonl').open('w') as events, (output / f'{name}.log').open('w') as log:
        # Keep compiler stderr in the Actions log; stdout is the Go JSON stream.
        with subprocess.Popen(command, cwd=BACKEND, stdout=subprocess.PIPE,
                              text=True, encoding='utf-8', errors='replace') as process:
            terminals = collect(process.stdout, events, log)
            result = process.wait()
    return {'command': command, 'exit_code': result,
            'wall_seconds': round(time.monotonic() - started, 3), 'events': terminals}


def markdown(report):
    if 'shard_attempts' in report:
        title = f"Go tests: {report['suite']} ({len(report['shard_attempts'])} parallel shards)"
    else:
        title = f"Go tests: {report['suite']} shard {report['shard'] + 1}/{report['total']}"
    rows = [f"### {title}", '',
            '| Command | Wall seconds | Exit code |', '| --- | ---: | ---: |']
    for result in report['runs']:
        label = (f"shard {result.get('shard', report['shard'])} / {result['part']}" if 'part' in result
                 else f"{result['command'][0]} {result['command'][-1]}")
        rows.append(f"| `{label}` | {result['wall_seconds']} | {result['exit_code']} |")
    events = [e for r in report['runs'] for e in r['events']]
    rows += ['', f"Test outcomes (includes subtests): {dict(Counter(e['Action'] for e in events if 'Test' in e))}", '',
             'Go-reported elapsed time excludes compilation/setup; cached results may replay old timings.',
             'Package/test times can overlap and must not be added to obtain wall time.']
    for title, test in [('Slowest packages', False), ('Slowest tests', True)]:
        rows += ['', f'#### {title}', '', '| Package / test | Seconds | Result |', '| --- | ---: | --- |']
        selected = sorted((e for e in events if ('Test' in e) == test and 'Elapsed' in e),
                          key=lambda e: -e['Elapsed'])[:30]
        for e in selected:
            label = (e.get('Package', '') + (' / ' + e['Test'] if test else '')).replace('|', '&#124;')
            rows.append(f"| {label} | {e['Elapsed']} | {e['Action']} |")
    return '\n'.join(rows) + '\n'


def save_report(report, output):
    (output / 'timings.json').write_text(json.dumps(report, indent=2) + '\n')
    summary = markdown(report)
    if 'coverage' in report:
        summary += '\nIntegration coverage: ' + report['coverage'] + '\n'
    (output / 'summary.md').write_text(summary)
    if os.environ.get('GITHUB_STEP_SUMMARY'):
        with open(os.environ['GITHUB_STEP_SUMMARY'], 'a') as target:
            target.write(summary)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('suite', choices=['unit', 'integration'])
    parser.add_argument('--shard', type=int, default=0)
    parser.add_argument('--total', type=int, default=1)
    parser.add_argument('--output', type=Path, required=True)
    args = parser.parse_args()
    if not 0 <= args.shard < args.total or (args.suite == 'integration' and args.total not in (1, INTEGRATION_TOTAL)):
        parser.error(f'invalid shard; integration supports 1 or {INTEGRATION_TOTAL} runners')
    output = args.output.resolve()
    output.mkdir(parents=True, exist_ok=True)
    report = {'suite': args.suite, 'shard': args.shard, 'total': args.total, 'runs': []}
    status = 0
    try:
        if args.suite == 'unit':
            run_unit(report, output)
        elif args.total == INTEGRATION_TOTAL:
            from integration_shards import run_shard
            run_shard(report, output, BACKEND, run_command)
        else:
            report['runs'].append(run_command(['make', 'test-integration', 'TEST_FLAGS=-json -count=1'], output, 'integration'))
        status = int(any(r['exit_code'] != 0 for r in report['runs']))
    finally:
        save_report(report, output)
    return status


if __name__ == '__main__':
    raise SystemExit(main())
