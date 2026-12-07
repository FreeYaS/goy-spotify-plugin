"""Package an already built plugin; never include account data or Soloist itself."""
import argparse, gzip, hashlib, json, os, subprocess, tarfile
from pathlib import Path
root = Path(__file__).resolve().parents[1]
parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument('--input', type=Path, default=root/'bin/plugins/spotify')
parser.add_argument('--out', type=Path, default=root/'dist')
args = parser.parse_args()
manifest = json.loads((args.input/'plugin.json').read_text())
runtime = json.loads((args.input/'runtime.json').read_text())
assert hashlib.sha256((args.input/'runtime.tar.gz').read_bytes()).hexdigest() == runtime['sha256']
args.out.mkdir(parents=True, exist_ok=True)
version = manifest['version']
name = f'goy-spotify-plugin-{version}-linux-arm64.tar.gz'
epoch = int(os.environ.get('SOURCE_DATE_EPOCH') or subprocess.check_output(['git', 'log', '-1', '--format=%ct'], cwd=root))
with (args.out/name).open('wb') as raw:
    with gzip.GzipFile(filename='', mode='wb', fileobj=raw, mtime=epoch) as gz:
        with tarfile.open(fileobj=gz, mode='w') as archive:
            for file in ['LICENSE', 'plugin.json', 'publisher.json', 'runtime.json', 'runtime.tar.gz', 'spotify']:
                path = root/file if file == 'LICENSE' else args.input/file
                info = archive.gettarinfo(str(path), arcname=file)
                info.uid = info.gid = 0
                info.uname = info.gname = ''
                info.mtime = epoch
                with path.open('rb') as data:
                    archive.addfile(info, data)
blob = (args.out/name).read_bytes()
metadata = {'id': manifest['id'], 'name': manifest['name'], 'description': manifest['description'], 'version': version,
            'api': manifest['api'], 'os': 'linux', 'arch': 'arm64',
            'url': f'https://github.com/FreeYaS/goy-spotify-plugin/releases/download/v{version}/{name}',
            'sha256': hashlib.sha256(blob).hexdigest(), 'size': len(blob), 'player': 'spotify'}
(root/'release.json').write_text(json.dumps(metadata, ensure_ascii=False, indent=2)+'\n')
(args.out/'SHA256SUMS').write_text(metadata['sha256']+'  '+name+'\n')
print(json.dumps(metadata, ensure_ascii=False))
