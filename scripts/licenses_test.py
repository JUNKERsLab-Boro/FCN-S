#!/usr/bin/env python3
"""Break a good release bundle in every way the gate must catch, and see that it does.

  licenses_test.py BUNDLE EVIDENCE.json...     BUNDLE: verified directory of the release; EVIDENCE: all builds

After each change to an archive the checksums are made right again, so what fails is the check meant, not the checksum."""
import copy,io,json,os,shutil,sys,tarfile,tempfile
sys.dont_write_bytecode=True; sys.path.insert(0,os.path.dirname(os.path.abspath(__file__))); import licenses as L
good,ev=sys.argv[1],[json.loads(L.text(p)) for p in sys.argv[2:]]; reg=L.register(); failed=[]
def expect(name,why,f):
    try: r=f()
    except L.Bad as x: r=str(x)
    r='\n'.join(r) if isinstance(r,list) else r or ''; ok=why in r if why else not r
    print('ok  ' if ok else 'FAIL',name,'->',(r.split('\n')[0][:150] or 'accepted')); ok or failed.append(name)
def bundle(change,resum=True):
    def f():
        with tempfile.TemporaryDirectory() as w:
            d=w+'/b'; shutil.copytree(good,d); change(d)
            if resum: L.sums(d)
            L.verify('release',d)
    return f
def inside(name,edit,arch='arm64'):
    """Change one file in an archive: edit(bytes) gives the new content, None removes it."""
    def f(d):
        p=f'{d}/fcns-linux-{arch}.tar.gz'; files={}
        with tarfile.open(p) as t:
            for m in t: files[os.path.basename(m.name)]=(t.extractfile(m).read(),m.mode)
        b=edit(files[name][0]) if name in files else edit(b''); files.pop(name,None)
        if b is not None: files[name]=(b,0o644 if '.' in name or name=='LICENSE' else 0o755)
        L.pack(p,files,0,1)
    return bundle(f)
def cut(a,b=''):
    def f(x): t=x.decode(); assert a in t,a; return t.replace(a,b).encode()
    return f
def js(change):
    def f(x): d=json.loads(x); change(d); return json.dumps(d).encode()
    return f
def source(drop=None,damage=None):
    def f(d):
        p=d+'/glibc-source.tar'
        with tarfile.open(p) as t: fs={m.name:t.extractfile(m).read() for m in t}
        with tarfile.open(p,'w') as t:
            for n,b in fs.items():
                if drop and drop in n: continue
                if damage and damage in n: b=b[:-1]+bytes([b[-1]^1])
                i=tarfile.TarInfo(n); i.size=len(b); t.addfile(i,io.BytesIO(b))
    return bundle(f)
def section(title):
    """Take a whole section out of THIRD-PARTY-LICENSES.txt."""
    def f(x):
        t=x.decode(); bar='='*78; a=t.index(f'\n{bar}\n{title}\n{bar}\n'); b=t.find(f'\n\n{bar}\n',a+len(title)+170); return (t[:a]+(t[b+1:] if b>0 else '')).encode()
    return f
T='THIRD-PARTY-LICENSES.txt'
expect('the bundle as it is','',bundle(lambda d:None))
expect('all builds as they are','',lambda:L.compare(ev,reg))
# licence texts
expect('no licence file in an archive','is missing',inside(T,lambda b:None))
expect('no LICENSE in an archive','is missing',inside('LICENSE',lambda b:None))
expect('no PATENTS of Go','licence text missing: Go: PATENTS',inside(T,section('Go: PATENTS')))
expect('no LICENSE of Go','licence text missing: Go: LICENSE',inside(T,section('Go: LICENSE')))
expect('no Inferno notice','notice missing',inside(T,cut('Vita Nuova Holdings'),'amd64'))
expect('no Rijndael notice','notice missing',inside(T,cut('Vincent Rijmen')))
expect('no fiat-crypto notice','notice missing',inside(T,cut('the fiat-crypto authors (see')))
expect('no Chromium licence','licence text missing',inside(T,cut('The Chromium Authors. All rights reserved.')))
for m,x in reg['modules'].items(): 
    if len(m)>1: expect(f'no licence of {m}','licence text missing',inside(T,section(f"{m} {x['version']}: {next(f for f in x['texts'] if '/' not in f)}")))
for n in reg['c']: expect(f'no licence of {n}','licence text missing',inside(T,section(f'{n}: copyright')))
expect('LGPL text altered','licence text',inside(T,cut('GNU LESSER GENERAL PUBLIC LICENSE','GNU')))
for o in reg['obligations']: expect(f"notice {o['id']} missing",'notice missing: '+o['id'],inside(T,cut(o['notice'].split('\n')[0])))
# sources, checksums, other files
expect('no source of glibc','source missing',bundle(lambda d:os.remove(d+'/glibc-source.tar')))
expect('source without the original archive','is missing or damaged',source(drop='.orig.'))
expect('no source of our own to relink','source missing: fcns-source',bundle(lambda d:os.remove(d+'/fcns-source.tar.gz')))
def ownsource(f):
    def g(d):
        p=d+'/fcns-source.tar.gz'
        with tarfile.open(p) as t: fs={m.name.split('/',1)[1]:(t.extractfile(m).read(),0o644) for m in t if m.isfile()}
        f(fs); L.pack(p,fs,0,1)
    return bundle(g)
expect('a module missing in our source','missing or different',ownsource(lambda fs:fs.pop('vendor/gopkg.in/yaml.v3/yaml.go')))
expect('a file changed in our source','missing or different',ownsource(lambda fs:fs.update({'internal/bbr/pacer.go':(b'x',0o644)})))
expect('source damaged','is missing or damaged',source(damage='.debian.'))
expect('wrong checksum','checksum does not match',bundle(lambda d:open(d+'/glibc-source.tar','ab').write(b'x') and None,False))
expect('no SHA256SUMS','SHA256SUMS is missing',bundle(lambda d:os.remove(d+'/SHA256SUMS'),False))
expect('a file more than expected','not expected',bundle(lambda d:open(d+'/extra','w').close()))
expect('one architecture missing','archive is missing',bundle(lambda d:os.remove(d+'/fcns-linux-arm64.tar.gz')))
expect('no SBOM','SBOM.spdx.json is missing',inside('SBOM.spdx.json',lambda b:None))
expect('a part missing in the SBOM','SBOM and BUILD-INFO.json differ',inside('SBOM.spdx.json',js(lambda d:d['packages'].pop())))
expect('no BUILD-INFO.json','BUILD-INFO.json is missing',inside('BUILD-INFO.json',lambda b:None))
expect('BUILD-INFO.json hides a module','built differently',inside('BUILD-INFO.json',js(lambda d:[b['modules'].pop('gopkg.in/yaml.v3') for b in d['binaries'].values()])))
expect('BUILD-INFO.json hides a C library','C libraries differ',inside('BUILD-INFO.json',js(lambda d:d['c'].pop('libdeflate-dev'))))
expect('another binary','is not the one in BUILD-INFO.json',inside('fcns-origin-linux-arm64',lambda b:b+b'x'))
# the builds against the register
def changed(f): e=copy.deepcopy(ev); f(e); return lambda:L.compare(e,reg)
def edited(f): r=copy.deepcopy(reg); f(r); return lambda:L.compare(ev,r)
M='gopkg.in/yaml.v3'
expect('a new module','not in the register: modules: example.com/new',changed(lambda e:e[0]['modules'].update({'example.com/new':e[0]['modules'][M]})))
expect('a module updated',f'{M} is v9',changed(lambda e:e[0]['modules'][M].update(version='v9')))
expect('a licence text changed','licence text changed or missing: '+M,changed(lambda e:e[0]['modules'][M]['texts'].update(LICENSE='0')))
expect('a new Go toolchain','Go toolchain is go9',changed(lambda e:e[0]['go'].update(version='go9')))
expect('a new notice in a source file','not in the register: notices',changed(lambda e:e[0]['notices'].update(x={'text':'Copyright X','files':['math/x.go']})))
expect('a new sign of foreign code','not in the register: hints',changed(lambda e:e[0]['hints'].update(x={'text':'copied from X','files':['math/x.go']})))
expect('foreign notice in our own code','in our own code',changed(lambda e:(e[0]['own'].update({'internal/x.go':'0'}),next(iter(e[0]['notices'].values()))['files'].append('internal/x.go'))))
expect('a new C library','not in the register: c: libnew',changed(lambda e:[x['c'].update(libnew=x['c']['libdeflate-dev']) for x in e if x['c']]))
expect('a C library updated','reviewed was',changed(lambda e:[x['c']['libc6-dev'].update(version='9') for x in e if x['c']]))
expect('other build settings','build settings differ',changed(lambda e:e[0]['go'].update(tags='race')))
expect('a build missing','builds missing',changed(lambda e:e.pop()))
expect('register entry nobody uses','in no build',edited(lambda r:r['modules'].update({'example.com/old':r['modules'][M]})))
for k in('modules','notices','hints','c'): expect(f'{k}: entry not reviewed','not reviewed',edited(lambda r:next(iter(r[k].values())).update(reviewed=None)))
expect('vendored code changed','vendored code changed',edited(lambda r:r['vendored']['bbr']['files'].update({'internal/bbr/pacer.go':'0'})))
expect('a decision that is none','no valid decision',edited(lambda r:next(iter(r['hints'].values())).update(decision='fine')))
def linked():
    r=copy.deepcopy(reg); next(x for x in r['hints'].values() if x['decision']=='absent').update(symbols=r'main\.main'); L_digest=L.digest; L.digest=lambda _:L_digest(reg)
    try: L.verify('release',good,r)
    finally: L.digest=L_digest
expect('code said to be absent is linked in','linked in after all',linked)
# publishing
def published(f): r=copy.deepcopy(reg); f(r); return lambda:L.gate(r)
def approve(r): [x.update(decision='covered') for x in r['hints'].values()]; [x.update(decision='included') for x in r['manual']]; r['approval']={'by':'x','date':'x','register':L.digest(r)}
expect('publishing without approval','the owner has not approved',published(lambda r:(approve(r),r.update(approval=None))))
expect('publishing with an open question','unresolved',published(lambda r:(approve(r),next(iter(r['hints'].values())).update(decision='unresolved'))))
expect('publishing after a change to the approved register','the owner has not approved',published(lambda r:(approve(r),r['go'].update(version='go9'))))
expect('publishing when all is approved','',published(approve))
if failed: sys.exit(f'{len(failed)} NOT CAUGHT: {failed}')
