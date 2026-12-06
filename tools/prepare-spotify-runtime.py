"""Prepare private ARM64 runtime, never install packages into host or firmware."""
import argparse,hashlib,json,lzma,re,subprocess,tarfile,urllib.request
from pathlib import Path
parser=argparse.ArgumentParser(description=__doc__)
parser.add_argument('--out',type=Path,default=Path(__file__).resolve().parents[1]/'deps'/'spotify-runtime')
P=parser.parse_args().out.resolve();P.mkdir(parents=True,exist_ok=True)
out=P/'runtime';out.mkdir(exist_ok=True)
index=P/'Packages-arm64.xz'
if not index.exists():
 with urllib.request.urlopen('https://deb.debian.org/debian/dists/trixie/main/binary-arm64/Packages.xz',timeout=40) as r:index.write_bytes(r.read())
packages={}
for block in lzma.decompress(index.read_bytes()).decode().split('\n\n'):
 fields={}
 for line in block.splitlines():
  if line and not line.startswith(' ') and ': ' in line:
   k,v=line.split(': ',1);fields[k]=v
 if 'Package' in fields:packages[fields['Package']]=fields
selected={};queue=['libc6','libatomic1','libpulse0','pulseaudio','pulseaudio-utils','libproxychains4']
while queue:
 name=queue.pop()
 if name in selected:continue
 p=packages[name];selected[name]=p
 for dependency in (p.get('Pre-Depends','')+','+p.get('Depends','')).split(','):
  choices=[re.split(r'[:\s(]',x.strip())[0] for x in dependency.split('|')]
  chosen=next((x for x in choices if x in packages),None)
  if chosen and chosen.startswith('lib') and chosen not in ('libc-bin',):queue.append(chosen)
report=[]
for name,p in sorted(selected.items()):
 deb=P/Path(p['Filename']).name
 if not deb.exists():
  with urllib.request.urlopen('https://deb.debian.org/debian/'+p['Filename'],timeout=40) as r:deb.write_bytes(r.read())
 assert hashlib.sha256(deb.read_bytes()).hexdigest()==p['SHA256'],name
 members=subprocess.check_output(['ar','t',str(deb)]).decode().splitlines();data=next(x for x in members if x.startswith('data.tar'))
 packed=P/(name+'-'+data);packed.write_bytes(subprocess.check_output(['ar','p',str(deb),data]))
 # libarchive supports both xz and zstd Debian archives.
 subprocess.run(['/usr/bin/tar','-xf',str(packed),'-C',str(out)],check=True)
 report.append({'package':name,'version':p['Version'],'sha256':p['SHA256'],'url':'https://deb.debian.org/debian/'+p['Filename']})
print(json.dumps({'packages':len(report),'root':str(out)}))
(P/'runtime-packages.json').write_text(json.dumps(report,indent=2)+'\n')
