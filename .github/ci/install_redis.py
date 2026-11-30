#!/usr/bin/env python3
"""Install a host Redis fixture from the official image, without apt or builds."""

import os
from pathlib import Path
import re
import shutil
import subprocess
import tempfile


# Share this exact image with backend-ci.yml's Redis service. Bundle musl and
# shared libraries so the fixture does not depend on the Ubuntu runner's ABI.
IMAGE = 'redis:7-alpine@sha256:7f7d30b7fdd09467bac58198a1f166dd69789d348d4fe859cccb20e0cf287fbe'


def command(args, **kwargs):
    return subprocess.run(args, check=True, text=True, stdout=subprocess.PIPE,
                          timeout=120, **kwargs).stdout.strip()


def install():
    if os.environ.get('GITHUB_ACTIONS') != 'true':
        raise RuntimeError('CI-only helper')
    runner_temp = Path(os.environ['RUNNER_TEMP'])
    github_path = Path(os.environ['GITHUB_PATH'])
    image = subprocess.run(['docker', 'image', 'inspect', IMAGE],
                           capture_output=True, timeout=30)
    if image.returncode:
        command(['docker', 'pull', IMAGE])
    root = Path(tempfile.mkdtemp(prefix='ci-redis-', dir=runner_temp))
    try:
        for name in ('bin', 'lib', 'usr/lib'):
            (root / name).mkdir(parents=True)
        # Never start a container or create a network. Tests still own ordinary
        # host processes, so their existing Kill/Wait cleanup remains effective.
        container = command(['docker', 'create', '--network', 'none', IMAGE])
        try:
            for source, destination in (
                ('/usr/local/bin/redis-server', 'redis-server'),
                ('/lib/.', 'lib'),
                ('/usr/lib/.', 'usr/lib'),
            ):
                command(['docker', 'cp', container + ':' + source,
                         str(root / destination)])
        finally:
            # The official image declares /data as a volume. Remove that empty
            # anonymous volume together with our stopped extraction container.
            command(['docker', 'rm', '-v', container])
        loaders = list((root / 'lib').glob('ld-musl-*.so.1'))
        if len(loaders) != 1 or not re.fullmatch(r'ld-musl-[\w-]+\.so\.1', loaders[0].name):
            raise RuntimeError('Expected one musl loader in the Redis image')
        wrapper = root / 'bin/redis-server'
        wrapper.write_text(
            '#!/usr/bin/env bash\nset -euo pipefail\n'
            'root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"\n'
            f'exec "$root/lib/{loaders[0].name}" '
            '--library-path "$root/lib:$root/usr/lib" "$root/redis-server" "$@"\n'
        )
        wrapper.chmod(0o755)
        version = command([str(wrapper), '--version'])
        if not version.startswith('Redis server v=7.'):
            raise RuntimeError('Unexpected Redis fixture version: ' + version)
        with github_path.open('a') as output:
            output.write(str(wrapper.parent) + '\n')
        print(version)
        return root
    except BaseException:
        shutil.rmtree(root)
        raise


if __name__ == '__main__':
    install()
