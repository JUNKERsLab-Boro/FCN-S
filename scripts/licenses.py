#!/usr/bin/env python3
"""Licences of what is really in the release binaries: collect, compare with the reviewed register, bundle, verify.

  licenses.py collect CONFIG BINDIR OUT.json [MAP...]  on the build machine, after the build: write down what went into BINDIR/fcns-*
  licenses.py check EVIDENCE.json...                   compare with licenses/register.json; anything unknown, changed, stale or unreviewed fails
  licenses.py bundle CONFIG INDIR OUTDIR               INDIR: binaries, evidence-CONFIG-ARCH.json, *-source.tar; write the archives and SHA256SUMS
  licenses.py verify CONFIG DIR                        unpack the archives and check them again, trusting nothing but the register
  licenses.py gate                                     may a tag be published? (nothing unresolved, the owner approved this very register)
  licenses.py propose EVIDENCE.json...                 print what is missing in the register, as JSON to review by hand

It finds what it can find (docs/LICENSING.md says what it cannot) and is no legal opinion."""
import collections,glob,hashlib,io,json,os,re,shutil,subprocess,sys,tarfile,tempfile
ROOT=os.path.dirname(os.path.dirname(os.path.abspath(__file__))); REGISTER=os.environ.get('FCNS_REGISTER',ROOT+'/licenses/register.json')
CMDS=('fcns-gateway','fcns-origin'); ARCHES=('amd64','arm64')
FILES='GoFiles CgoFiles CFiles CXXFiles MFiles HFiles FFiles SFiles SwigFiles SwigCXXFiles SysoFiles EmbedFiles'.split()
LICENCE_FILE=re.compile(r'(LICEN[SC]E|COPYING|NOTICE|PATENTS|COPYRIGHT)([.\-_].*)?$',re.I)

class Bad(Exception): pass
def need(ok,msg):
    if not ok: raise Bad(msg)
def run(*c,**k): return subprocess.run(c,check=True,capture_output=True,text=True,**k).stdout
def sha(b): return hashlib.sha256(b if isinstance(b,bytes) else b.encode()).hexdigest()
def filesha(p):
    with open(p,'rb') as f: return sha(f.read())
def text(p):
    with open(p,encoding='utf-8',errors='replace') as f: return f.read()
def register(): return json.loads(text(REGISTER))

# --- notices inside source files
# Go's own standard header says nothing new: Go's LICENSE is always included.
GO_HEADER=re.compile(r'(Portions )?Copyright (\(c\) )?\d{4}(-\d{4})?,? The Go Authors\. All rights reserved\.?\s*(Use of this source code is governed by (a|the)\s+BSD-style\s+license that can be\s+found in the LICENSE file\.?)?',re.I)
NOTICE=re.compile(r'copyright|©|public domain|permission (is hereby|to use)|redistribut|licensed under|SPDX-License|all rights reserved',re.I)
# Words that say code came from elsewhere although no notice stands there. Each needs a decision in the register.
HINT=re.compile(r'\b(derived|adapted|ported|translated|copied|taken|borrowed|converted|port|translation|copy)\b[^.]{0,30}\b(from|of)\b[^.]{0,80}(https?:|\.cc?\b|\.pl\b|\.go\b|C\+\+|\bC code|implementation|project|library|kernel|reference|musl|FreeBSD|glibc|snappy|OpenSSL|BoringSSL|Abseil|LLVM|Chromium|quic-go)'
 r'|cryptogams|fiat.crypto|unicode\.org|(OpenSSL|BoringSSL|Linux Kernel|musl|Abseil|LLVM|jemalloc|tcmalloc|Plan 9|Keccak-)[^.]{0,60}(code|implementation|comment|\.c\b)|(code|implementation)[^.]{0,20} (from|by) (OpenSSL|BoringSSL|Linux|musl|Abseil|LLVM|Intel)|based on (the )?(code|implementation|source|work|reference)'
 r'|\b(adapted|ported|translated|lifted|borrowed)\b[^.]{0,40}\bfrom\b|\bcode\b[^.]{0,40}\bcopied from\b',re.I)
def comments(src):
    src=re.sub(r'/\*(.*?)\*/',lambda m:'\n'.join('// '+x for x in m[1].split('\n')),src,flags=re.S); cur=[]
    for l in src.split('\n')+['']:
        l=l.strip()
        if l.startswith('//'): cur.append(re.sub(r'^//+ ?','',l))
        elif cur: yield '\n'.join(cur); cur=[]
def scan(src):
    for b in comments(src):
        t=GO_HEADER.sub('',' '.join(b.split()))
        if NOTICE.search(t): yield 'notices',sha(t)[:16],b
        elif HINT.search(t): yield 'hints',sha(t)[:16],b

# --- collect
def golist(cfg,arch):
    out=run('go','list','-deps','-tags',cfg['tags'],'-json=ImportPath,Dir,Standard,Module,'+','.join(FILES),*('./cmd/'+c for c in CMDS),cwd=ROOT,env=dict(os.environ,GOOS='linux',GOARCH=arch,CGO_ENABLED=cfg['cgo']))
    d=json.JSONDecoder(); i=0
    while out[i:].strip():
        while out[i].isspace(): i+=1
        p,i=d.raw_decode(out,i); yield p
def buildinfo(path):
    r={'go':None,'modules':{},'settings':{}}
    for n,l in enumerate(run('go','version','-m',path).split('\n')):
        f=l.strip().split('\t')
        if n==0: r['go']=l.rsplit(': ',1)[1].split()[0]
        elif f[0]=='dep': r['modules'][f[1]]={'version':f[2],'sum':f[3] if len(f)>3 else ''}
        elif f[0]=='=>': raise Bad(f'{path}: replaced module {l.strip()}: not supported, its origin would be hidden')
        elif f[0]=='build': k,_,v=f[1].partition('='); r['settings'][k]=v
    return r
def cparts(maps):
    """The objects and archive members the linker took, from its map files, by Debian package."""
    used=collections.defaultdict(set)
    for m in maps:
        t=text(m)
        for a,o in re.findall(r'^(/\S+\.a)\((\S+?)\)',t,re.M): used[os.path.realpath(a)].add(o)
        for o in re.findall(r'^LOAD (/\S+\.o)$',t,re.M):
            if not o.startswith(tempfile.gettempdir()+'/go-'): used[os.path.realpath(o)].add(os.path.basename(o))
        need(used,f'{m}: no objects found in the linker map')
    pk={}
    for f,members in sorted(used.items()):
        try: name=run('dpkg','-S',f).split(':')[0]
        except subprocess.CalledProcessError: raise Bad(f'{f} is linked in but belongs to no package')
        v,sv,s=run('dpkg-query','-W','-f','${Version}|${source:Version}|${source:Package}',name).split('|')
        pk.setdefault(name,{'version':v,'source':s,'source_version':sv,'files':{}})['files'][os.path.basename(f)]=sorted(members)
    return pk
def collect(config,bindir,out,maps):
    reg=register(); cfg=reg['configs'][config]; arch=run('go','env','GOARCH').strip(); texts={}; goroot=run('go','env','GOROOT').strip()
    def keep(p): s=sha(text(p)); texts[s]=text(p); return s
    e={'config':config,'arch':arch,'go':{'version':run('go','env','GOVERSION').strip(),'GOOS':'linux','GOARCH':arch,'CGO_ENABLED':cfg['cgo'],'tags':cfg['tags'],'image':os.environ.get('FCNS_BUILD_IMAGE','')},
       'commit':run('git','rev-parse','HEAD',cwd=ROOT).strip(),'time':int(run('git','show','-s','--format=%ct','HEAD',cwd=ROOT)),
       'binaries':{},'modules':{},'stdlib':{'texts':{},'files':{}},'own':{},'notices':{},'hints':{},'c':{},'texts':texts}
    for n in('LICENSE','PATENTS'): e['stdlib']['texts'][n]=keep(f'{goroot}/{n}')
    for p in golist(cfg,arch):
        m=p.get('Module') or {}
        if p.get('Standard'): root,into,pre=goroot+'/src',e['stdlib'],''
        elif m.get('Main'): root,into,pre=ROOT,None,''
        else:
            need(not m.get('Replace'),f"{m['Path']} is replaced"); root=m['Dir']; pre=f"{m['Path']}@{m['Version']}/"
            into=e['modules'].setdefault(m['Path'],{'version':m['Version'],'sum':m.get('Sum',''),'texts':{},'files':{}})
        d=p['Dir']
        while into is not None: # licence files beside the package and above it, up to the module's root
            for f in sorted(os.listdir(d)):
                if LICENCE_FILE.match(f) and os.path.isfile(f'{d}/{f}') and not f.endswith('.go'): into['texts'][os.path.relpath(f'{d}/{f}',root)]=keep(f'{d}/{f}')
            if os.path.realpath(d)==os.path.realpath(root): break
            d=os.path.dirname(d)
        for k in FILES:
            for f in p.get(k) or []:
                path=os.path.join(p['Dir'],f); rel=os.path.relpath(path,root)
                (into['files'] if into is not None else e['own'])[rel]=filesha(path)
                need(k!='SysoFiles',f'{pre}{rel}: a precompiled object, its contents are unknown')
                if k=='EmbedFiles': need(LICENCE_FILE.match(f),f'{pre}{rel}: embedded data, not looked into')
                for kind,h,b in scan(text(path)):
                    x=e[kind].setdefault(h,{'text':b,'files':[]}); x['files']=sorted({*x['files'],pre+rel})
    for m,x in e['modules'].items(): need(x['texts'],f'{m}: no licence file')
    for c in CMDS:
        f=f'{bindir}/{c}'+(f'-linux-{arch}' if os.path.exists(f'{bindir}/{c}-linux-{arch}') else ''); i=buildinfo(f); s=i['settings']
        need(i['go']==e['go']['version'],f'{f}: built with {i["go"]}'); want={'GOOS':'linux','GOARCH':arch,'CGO_ENABLED':cfg['cgo'],'-tags':cfg['tags'].replace(' ',','),'-trimpath':'true'}
        for k,v in want.items(): need(s.get(k,'')==v,f'{f}: {k}={s.get(k)!r}, expected {v!r}')
        for m,x in i['modules'].items(): need(m in e['modules'] and e['modules'][m]['version']==x['version'],f'{f}: contains {m} {x["version"]}, which go list does not show')
        e['binaries'][c]=dict(i,sha256=filesha(f),size=os.path.getsize(f))
    need({m for b in e['binaries'].values() for m in b['modules']}==set(e['modules']),'go list shows modules that are in no binary')
    need(bool(maps)==(cfg['cgo']=='1'),'a cgo build needs its linker maps, another has none')
    if maps:
        e['c']=cparts(maps)
        for n,x in e['c'].items():
            f=f'/usr/share/doc/{n}/copyright'; x['texts']={'copyright':keep(f)}
            for l in sorted(set(re.findall(r'/usr/share/common-licenses/([A-Za-z0-9.+-]*[A-Za-z0-9])',text(f)))): x['texts'][l]=keep('/usr/share/common-licenses/'+l)
    with open(out,'w') as f: json.dump(e,f,indent=1,sort_keys=True)
    print(f"{out}: {e['go']['version']} linux/{arch} {config}: {len(e['modules'])} modules, {len(e['stdlib']['files'])} standard library files, {len(e['notices'])} notices, {len(e['hints'])} hints, C: {', '.join(e['c']) or 'none'}")

# --- check
DECISIONS={'covered':'its notice is in the file anyway','included':'a text in licenses/ is added for it','absent':'not in the binaries (checked by symbol)','no-code':'names a fact, an idea or code of the same project','noted':'nothing to add, reason given','unresolved':'not known; blocks publishing'}
def compare(evidence,reg,complete=True):
    """Problems, as text. complete: the evidence is all configurations, so entries nobody uses are stale."""
    bad=[]; used=collections.defaultdict(set)
    def entry(kind,key,what):
        used[kind].add(key); x=reg[kind].get(key)
        if x is None: bad.append(f'not in the register: {kind}: {key}: {what}')
        elif not x.get('reviewed'): bad.append(f'not reviewed: {kind}: {key}'); return None
        return x
    def texts(x,have,what):
        for f in sorted({*have,*x['texts']}):
            if have.get(f)!=x['texts'].get(f): bad.append(f'licence text changed or missing: {what}: {f}')
    for e in evidence:
        w=f"{e['config']}/{e['arch']}"; g=reg['go']
        if e['go']['version']!=g['version']: bad.append(f"Go toolchain is {e['go']['version']}, reviewed was {g['version']}: review again")
        if not g.get('reviewed'): bad.append('not reviewed: go')
        c=reg['configs'].get(e['config'])
        if not c or (c['cgo'],c['tags'])!=(e['go']['CGO_ENABLED'],e['go']['tags']): bad.append(f'{w}: build settings differ from the register')
        for f,h in e['stdlib']['texts'].items():
            used['go'].add(f)
            if g['texts'].get(f)!=h or f"{e['config']}/{e['arch']}" not in g['builds'].get(f,[]): bad.append(f'licence text changed or missing: Go: {f}')
        for m,x in e['modules'].items():
            r=entry('modules',m,x['version'])
            if r:
                if r['version']!=x['version']: bad.append(f"{m} is {x['version']}, reviewed was {r['version']}")
                for f,h in x['texts'].items():
                    used['module texts'].add((m,f))
                    if r['texts'].get(f)!=h: bad.append(f'licence text changed or missing: {m}: {f}')
        for kind in('notices','hints'):
            for h,x in e[kind].items(): entry(kind,h,x['files'][0]+': '+' '.join(x['text'].split())[:90])
        for n,x in e['c'].items():
            r=entry('c',n,x['version'])
            if r:
                if r['version']!=x['version']: bad.append(f"{n} is {x['version']}, reviewed was {r['version']}")
                texts(r,x['texts'],n)
                new=sorted(set(x['files'])-set(r['files']))
                if new: bad.append(f'{n}: linked files not reviewed: {new}')
    for n,v in reg['vendored'].items():
        if not v.get('reviewed'): bad.append(f'not reviewed: vendored: {n}')
        have={os.path.relpath(p,ROOT):filesha(p) for d in v['dirs'] for p in glob.glob(f'{ROOT}/{d}/**/*',recursive=True) if os.path.isfile(p)}
        for f in sorted({*have,*v['files']}):
            if have.get(f)!=v['files'].get(f): bad.append(f'vendored code changed: {f}')
        for f in v['texts']: 
            if f not in have: bad.append(f'licence text changed or missing: {n}: {f}')
    dirs=tuple(d+'/' for v in reg['vendored'].values() for d in v['dirs'])
    for e in evidence:
        for h,x in e['notices'].items():
            for f in x['files']:
                if f in e['own'] and not f.startswith(dirs): bad.append(f'{f}: a notice of somebody else in our own code, not listed as vendored')
    ids={m['id'] for m in reg['manual'] if m.get('text')}
    for k,x in [*reg['hints'].items(),*((m['id'],m) for m in reg['manual'])]:
        d=x.get('decision')
        if d not in DECISIONS or not x.get('reason') or (d=='absent' and not x.get('symbols')) or (d=='included' and x.get('by',k) not in ids): bad.append(f'no valid decision: {k}: {d}')
    for m in reg['manual']:
        if not m.get('reviewed'): bad.append(f"not reviewed: manual: {m['id']}")
        if m.get('text') and (not os.path.exists(f"{ROOT}/{m['text']}") or filesha(f"{ROOT}/{m['text']}")!=m['sha256']): bad.append(f"licence text changed or missing: {m['id']}: {m['text']}")
    if complete:
        for kind in('modules','notices','hints','c'):
            for k in sorted(set(reg[kind])-used[kind]): bad.append(f'in the register but in no build: {kind}: {k}')
        for m,r in reg['modules'].items():
            for f in r['texts']:
                if m in used['modules'] and (m,f) not in used['module texts']: bad.append(f'licence text changed or missing: {m}: {f}')
        for f in set(reg['go']['texts'])-used['go']: bad.append(f'licence text changed or missing: Go: {f}')
        got={(e['config'],e['arch']) for e in evidence}; want={(c,a) for c in reg['configs'] for a in ARCHES}
        if got!=want: bad.append(f'builds missing: {sorted(want-got)}')
    return list(dict.fromkeys(bad))
def unresolved(reg):
    return [f"hints: {k}: {x['where']}: {x['reason']}" for k,x in reg['hints'].items() if x['decision']=='unresolved']+[f"manual: {m['id']}: {m['reason']}" for m in reg['manual'] if m['decision']=='unresolved']
def digest(reg): return sha(json.dumps({k:v for k,v in reg.items() if k!='approval'},sort_keys=True))
def gate(reg):
    bad=[f'unresolved: {x}' for x in unresolved(reg)]; a=reg.get('approval') or {}
    if a.get('register')!=digest(reg) or not a.get('by') or not a.get('date'): bad.append(f'the owner has not approved this register ({digest(reg)})')
    return bad

# --- bundle
def licences(e,reg):
    """THIRD-PARTY-LICENSES.txt for one architecture, made from the evidence alone (and the texts of the manual entries)."""
    o=[]; T=e['texts']
    def part(title,body): o.append(f"\n{'='*78}\n{title}\n{'='*78}\n\n{body.strip(chr(10))}\n")
    lines=[('FCN-S','MIT'),(f"Go {e['go']['version']} runtime and standard library",reg['go']['license'])]
    lines+=[(f"{m} {x['version']}",reg['modules'][m]['license']) for m,x in e['modules'].items()]+[(n+' (in the source of FCN-S)',v['license']) for n,v in reg['vendored'].items()]
    lines+=[(f"{n} {x['version']} (linked statically)",reg['c'][n]['license']) for n,x in e['c'].items()]
    o.append(f"Software in the FCN-S binaries for linux/{e['arch']} ({e['config']}), commit {e['commit']}\n\nMade by scripts/licenses.py from what the build used. BUILD-INFO.json has the details.\n\n"+'\n'.join(f'  {a}\n      {b}' for a,b in lines)+'\n')
    for x in reg['obligations']:
        if x['component'] in e['c']: o.append('\n'+x['notice']+'\n')
    part('FCN-S: LICENSE',text(ROOT+'/LICENSE'))
    for f,h in e['stdlib']['texts'].items(): part(f'Go: {f}',T[h])
    for m,x in e['modules'].items():
        for f,h in x['texts'].items(): part(f"{m} {x['version']}: {f}",T[h])
    for n,v in reg['vendored'].items():
        for f in v['texts']: part(f'{n}: {f}',text(f'{ROOT}/{f}'))
    done={}
    for n,x in e['c'].items():
        for f,h in x['texts'].items():
            part(f'{n}: {f}',T[h] if h not in done else f'The same text as under "{done[h]}".'); done.setdefault(h,f'{n}: {f}')
    for m in reg['manual']:
        if m.get('text'): part(m['title'],text(f"{ROOT}/{m['text']}"))
    part('Notices inside source files','Some of these files may not have ended up in the binaries: the linker leaves out what is not used.')
    for h,x in e['notices'].items():
        n=len(x['files'])-4; o.append('---- '+', '.join(x['files'][:4])+(f' and {n} more files' if n>0 else '')+'\n\n'+x['text'].strip('\n')+'\n')
    return '\n'.join(o)
def info(e,reg):
    r={k:e[k] for k in('config','commit','go','c','own')}; r['register']=digest(reg); r['binaries']={k:dict(v) for k,v in e['binaries'].items()}
    r['modules']=e['modules']; r['stdlib']=e['stdlib']; r['notices']={h:x['files'] for h,x in e['notices'].items()}; r['hints']={h:dict(files=x['files'],decision=reg['hints'][h]['decision']) for h,x in e['hints'].items()}
    r['vendored']={n:v['files'] for n,v in reg['vendored'].items()}; r['sources']=sorted({reg['c'][n]['source'] for n in e['c'] if reg['c'][n].get('source')}|({reg['relink']} if e['c'] else set())); r['unresolved']=unresolved(reg)
    return r
def sbom(e,reg):
    from datetime import datetime,timezone
    P=[]; R=[]
    def add(name,version,lic,kind,**k):
        i='SPDXRef-'+re.sub(r'[^A-Za-z0-9.-]','-',f'{kind}-{name}')
        P.append(dict({'SPDXID':i,'name':name,'versionInfo':version,'downloadLocation':'NOASSERTION','filesAnalyzed':False,'licenseConcluded':'NOASSERTION','licenseDeclared':lic,'copyrightText':'NOASSERTION'},**k)); return i
    ref=lambda p:{'externalRefs':[{'referenceCategory':'PACKAGE-MANAGER','referenceType':'purl','referenceLocator':p}]}
    bins=[add(b,e['commit'][:12],'MIT','binary',checksums=[{'algorithm':'SHA256','checksumValue':x['sha256']}],primaryPackagePurpose='APPLICATION') for b,x in e['binaries'].items()]
    parts=[(add('go-stdlib',e['go']['version'],reg['go']['spdx'],'go',**ref('pkg:golang/std@'+e['go']['version'][2:])),'CONTAINS')]
    parts+=[(add(m,x['version'],reg['modules'][m]['spdx'],'module',**ref(f"pkg:golang/{m}@{x['version']}")),'CONTAINS') for m,x in e['modules'].items()]
    parts+=[(add(n,v['version'],v['spdx'],'vendored'),'CONTAINS') for n,v in reg['vendored'].items()]
    parts+=[(add(n,x['version'],reg['c'][n]['spdx'],'debian',**ref(f"pkg:deb/debian/{n}@{x['version'].replace('+','%2B')}?arch={e['arch']}")),'STATIC_LINK') for n,x in e['c'].items()]
    for b in bins:
        R.append({'spdxElementId':'SPDXRef-DOCUMENT','relationshipType':'DESCRIBES','relatedSpdxElement':b})
        R+=[{'spdxElementId':b,'relationshipType':t,'relatedSpdxElement':p} for p,t in parts]
    name=f"fcns-linux-{e['arch']}-{e['config']}"
    extracted=[{'licenseId':k,'extractedText':v,'name':k[11:]} for k,v in reg['spdx_refs'].items() if any(k in p['licenseDeclared'] for p in P)]
    return {'spdxVersion':'SPDX-2.3','dataLicense':'CC0-1.0','SPDXID':'SPDXRef-DOCUMENT','name':name,'documentNamespace':f"https://github.com/JUNKERsLab-Boro/FCN-S/spdx/{name}-{e['commit']}",
        'creationInfo':{'created':datetime.fromtimestamp(e['time'],timezone.utc).strftime('%Y-%m-%dT%H:%M:%SZ'),'creators':['Tool: FCN-S-scripts/licenses.py']},
        'comment':'A list of parts, not a statement that every licence obligation is met.','packages':P,'relationships':R,**({'hasExtractedLicensingInfos':extracted} if extracted else {})}
def archive(config,arch): return f'fcns-linux-{arch}'+('' if config=='release' else '-'+config)
def pack(path,files,mtime,level=9):
    import gzip
    with open(path,'wb') as raw,gzip.GzipFile('',"wb",level,raw,mtime=mtime) as z,tarfile.open(fileobj=z,mode='w') as t:
        d=os.path.basename(path)[:-7]
        for n,(b,mode) in sorted(files.items()):
            i=tarfile.TarInfo(f'{d}/{n}'); i.size,i.mode,i.mtime=len(b),mode,mtime; t.addfile(i,io.BytesIO(b))
def sums(d):
    fs=sorted(f for f in os.listdir(d) if f!='SHA256SUMS')
    with open(d+'/SHA256SUMS','w') as o: o.writelines(f'{filesha(d+"/"+f)}  {f}\n' for f in fs)
def bundle(config,ind,out):
    reg=register(); os.makedirs(out,exist_ok=True); need(not os.listdir(out),f'{out} is not empty')
    for arch in ARCHES:
        e=json.loads(text(f'{ind}/evidence-{config}-{arch}.json')); files={}
        for c in CMDS:
            with open(f'{ind}/{c}-linux-{arch}','rb') as f: b=f.read()
            need(sha(b)==e['binaries'][c]['sha256'],f'{c}-linux-{arch} is not the file that was looked at'); files[f'{c}-linux-{arch}']=(b,0o755)
        J=lambda x:json.dumps(x,indent=1,sort_keys=True,ensure_ascii=False).encode()+b'\n'
        files.update({'LICENSE':(text(ROOT+'/LICENSE').encode(),0o644),'THIRD-PARTY-LICENSES.txt':(licences(e,reg).encode(),0o644),'BUILD-INFO.json':(J(info(e,reg)),0o644),'SBOM.spdx.json':(J(sbom(e,reg)),0o644)})
        del files['THIRD-PARTY-LICENSES.txt']
        pack(f'{out}/{archive(config,arch)}.tar.gz',files,e['time'])
        for s in info(e,reg)['sources']: need(os.path.exists(f'{ind}/{s}'),f'source missing: {s}'); shutil.copy(f'{ind}/{s}',out)
    sums(out); print(text(out+'/SHA256SUMS'),end='')

# --- verify
def dsc(path,source,version):
    """The tar holds the Debian source package, complete and unchanged (checksums of its .dsc)."""
    with tarfile.open(path) as t: have={os.path.basename(m.name):t.extractfile(m).read() for m in t if m.isfile()}
    d=[n for n in have if n.endswith('.dsc')]; need(len(d)==1,f'{path}: no .dsc'); s=have[d[0]].decode()
    need(re.search(rf'^Source: {re.escape(source)}$',s,re.M) and re.search(rf'^Version: {re.escape(version)}$',s,re.M),f'{path}: is not the source of {source} {version}')
    fs=re.findall(r'^ ([0-9a-f]{64}) (\d+) (\S+)$',s,re.M); need(any('.orig.' in f for *_,f in fs) and any('.debian.' in f for *_,f in fs),f'{path}: its .dsc lists no sources')
    for h,_,f in fs: need(f in have and sha(have[f])==h,f'{path}: {f} is missing or damaged')
def gosource(path,b):
    """The tar holds every file of ours and of the modules that was compiled, unchanged: what relinking with another C library needs."""
    with tarfile.open(path) as t: have={m.name.split('/',1)[1]:sha(t.extractfile(m).read()) for m in t if m.isfile()}
    want={**b['own'],**{f'vendor/{m}/{f}':h for m,x in b['modules'].items() for f,h in x['files'].items()}}
    bad=[f for f,h in want.items() if have.get(f)!=h]+[f for f in('go.mod','go.sum','vendor/modules.txt','scripts/release-build.sh','LICENSE') if f not in have]
    need(not bad,f'{path}: missing or different: {bad[:3]}')
def verify(config,d,reg=None):
    reg=reg or register(); lines=[l.split('  ',1) for l in text(d+'/SHA256SUMS').splitlines()] if os.path.exists(d+'/SHA256SUMS') else []; need(lines,'SHA256SUMS is missing')
    need(sorted(f for _,f in lines)==sorted(f for f in os.listdir(d) if f!='SHA256SUMS'),'SHA256SUMS does not list exactly the files there are')
    for h,f in lines: need(filesha(f'{d}/{f}')==h,f'checksum does not match: {f}')
    want={archive(config,a)+'.tar.gz' for a in ARCHES}; squash=lambda s:' '.join(s.split())
    need({f for _,f in lines if f.startswith('fcns-linux-')}==want,'an archive is missing or not expected'); expect=set(want)
    for arch in ARCHES:
        n=archive(config,arch)
        with tempfile.TemporaryDirectory() as w:
            with tarfile.open(f'{d}/{n}.tar.gz') as t: 
                need(all(m.isfile() and re.fullmatch(re.escape(n)+r'/[\w.-]+',m.name) for m in t),f'{n}: unexpected entries'); t.extractall(w,filter='data')
            w+='/'+n; bins=[f'{c}-linux-{arch}' for c in CMDS]
            for f in(*bins,'LICENSE','THIRD-PARTY-LICENSES.txt','BUILD-INFO.json','SBOM.spdx.json'): need(os.path.exists(f'{w}/{f}'),f'{n}: {f} is missing')
            need(sorted(os.listdir(w))==sorted([*bins,'LICENSE','THIRD-PARTY-LICENSES.txt','BUILD-INFO.json','SBOM.spdx.json']),f'{n}: files not expected')
            b=json.loads(text(w+'/BUILD-INFO.json')); s=json.loads(text(w+'/SBOM.spdx.json')); L=squash(text(w+'/THIRD-PARTY-LICENSES.txt')); need(b['register']==digest(reg),f'{n}: made with another register')
            need(b['config']==config and b['go']['GOARCH']==arch and b['go']['version']==reg['go']['version'] and b['go']['CGO_ENABLED']==reg['configs'][config]['cgo'] and b['go']['tags']==reg['configs'][config]['tags'],f'{n}: build settings differ from the register')
            for c in CMDS: # what the binaries themselves say
                i=buildinfo(f'{w}/{c}-linux-{arch}'); x=b['binaries'][c]; need(filesha(f'{w}/{c}-linux-{arch}')==x['sha256'],f'{n}: {c} is not the one in BUILD-INFO.json')
                need(i['go']==x['go'] and i['modules']==x['modules'] and i['settings']==x['settings'],f'{n}: {c} was built differently from what BUILD-INFO.json says')
                need(i['settings'].get('vcs.modified')=='false' and i['settings'].get('vcs.revision')==b['commit'],f'{n}: {c} was not built from the clean commit {b["commit"]}')
                for m,v in i['modules'].items(): need(reg['modules'].get(m,{}).get('version')==v['version'],f'{n}: {c} contains {m} {v["version"]}, not in the register')
            need(set(b['c'])==(set(reg['c']) if reg['configs'][config]['cgo']=='1' else set()),f'{n}: C libraries differ from the register')
            # every text the register demands, word for word (the register has the hashes, so look up by section)
            sec=dict(re.findall(r'^={78}\n([^\n]+)\n={78}\n\n(.*?)(?=\n\n={78}\n|\Z)',text(w+'/THIRD-PARTY-LICENSES.txt'),re.M|re.S)); short=lambda t:sha(squash(t))
            def demand(title,h,known):
                need(title in sec,f'{n}: licence text missing: {title}'); t=sec[title]; m=re.fullmatch(r'The same text as under "(.+)"\.',t.strip())
                if m: need(m[1] in sec,f'{n}: licence text missing: {m[1]}'); t=sec[m[1]]
                need(short(t)==known.get(h),f'{n}: licence text altered: {title}')
            nm='\n'.join(l.split(None,2)[-1] for c in CMDS for l in run('go','tool','nm',f'{w}/{c}-linux-{arch}').split('\n') if l.strip()); need('main.main' in nm,f'{n}: no symbols to check')
            for x in reg['hints'].values():
                if x['decision']=='absent': need(not re.search(x['symbols'],nm),f"{n}: linked in after all: {x['where']} ({x['symbols']})")
            if b['c']: need(os.path.exists(f"{d}/{reg['relink']}"),f"source missing: {reg['relink']}"); gosource(f"{d}/{reg['relink']}",b); expect.add(reg['relink'])
            S=reg['squashed']
            for f,h in reg['go']['texts'].items():
                if f'{config}/{arch}' in reg['go']['builds'][f]: demand(f'Go: {f}',h,S)
            for m,x in b['modules'].items():
                for f in x['texts']: need(f in reg['modules'][m]['texts'],f'{n}: {m}: {f} not in the register'); demand(f"{m} {x['version']}: {f}",reg['modules'][m]['texts'][f],S)
                need(any('/' not in f for f in x['texts']),f'{n}: licence text missing: {m}')
            for c,x in b['c'].items():
                r=reg['c'].get(c); need(r and r['version']==x['version'],f'{n}: {c} {x["version"]} not in the register')
                for f,h in r['texts'].items(): demand(f'{c}: {f}',h,S)
                if r.get('source'): p=f"{d}/{r['source']}"; need(os.path.exists(p),f"source missing: {r['source']} for {c}"); dsc(p,x['source'],x['source_version']); expect.add(r['source'])
            for o in reg['obligations']:
                if o['component'] in b['c']: need(squash(o['notice']) in L,f"{n}: notice missing: {o['id']}")
            for v,x in reg['vendored'].items():
                for f in x['texts']: need(sec.get(f'{v}: {f}') and squash(sec[f'{v}: {f}'])==squash(text(f'{ROOT}/{f}')),f'{n}: licence text missing: {v}: {f}')
            for m in reg['manual']:
                if m.get('text'): need(sec.get(m['title']) and squash(sec[m['title']])==squash(text(f"{ROOT}/{m['text']}")),f"{n}: licence text missing: {m['title']}")
            have={sha(GO_HEADER.sub('',squash(t)))[:16] for t in re.split(r'^---- .*$',text(w+'/THIRD-PARTY-LICENSES.txt'),flags=re.M)[1:]}
            for h in b['notices']: need(h in reg['notices'],f'{n}: notice {h} not in the register'); need(h in have,f"{n}: notice missing: {reg['notices'][h]['what']}")
            for h,x in reg['notices'].items():
                if f'{config}/{arch}' in x['builds']: need(h in have,f"{n}: notice missing: {x['what']}")
            need(squash(text(w+'/LICENSE'))==squash(text(ROOT+'/LICENSE')),f'{n}: LICENSE differs')
            got={(p['name'],p['versionInfo']) for p in s['packages']}; must={('go-stdlib',b['go']['version'])}|{(m,x['version']) for m,x in {**b['modules'],**b['c']}.items()}|{(v,x['version']) for v,x in reg['vendored'].items()}|{(c,b['commit'][:12]) for c in CMDS}
            need(s['spdxVersion']=='SPDX-2.3' and got==must,f'{n}: SBOM and BUILD-INFO.json differ: {sorted(got^must)}')
    need({f for _,f in lines}==expect,f'files not expected: {sorted({f for _,f in lines}-expect)}')

def propose(evidence,reg):
    o={k:{} for k in('modules','notices','hints','c')}; sq={}; gb=collections.defaultdict(list); b=collections.defaultdict(set); go={}
    for e in evidence:
        for h,t in e['texts'].items(): sq[h]=sha(' '.join(t.split()))
        for f in e['stdlib']['texts']: gb[f].append(f"{e['config']}/{e['arch']}")
        go={'version':e['go']['version'],'texts':{**go.get('texts',{}),**e['stdlib']['texts']},'builds':gb}
        for m,x in e['modules'].items(): y=o['modules'].setdefault(m,{'version':x['version'],'license':None,'spdx':None,'texts':{},'reviewed':None}); y['texts'].update(x['texts'])
        for n,x in e['c'].items(): y=o['c'].setdefault(n,{'version':x['version'],'license':None,'spdx':None,'source':None,'texts':x['texts'],'files':[],'reviewed':None}); y['files']=sorted({*y['files'],*x['files']})
        for k in('notices','hints'):
            for h,x in e[k].items():
                if k=='notices': b[h].add(f"{e['config']}/{e['arch']}"); o[k][h]={'what':x['files'][0],'builds':sorted(b[h]),'reviewed':None}
                else: o[k][h]={'where':x['files'][0],'decision':None,'reason':' '.join(x['text'].split())[:300],'reviewed':None}
    return dict(o,go=go,squashed=sq)
def main(a):
    if a[0]=='collect': collect(a[1],a[2],a[3],a[4:])
    elif a[0]=='bundle': bundle(a[1],a[2],a[3])
    elif a[0]=='verify': verify(a[1],a[2]); print(f'{a[2]}: archives, texts, sources and checksums agree with the register')
    elif a[0] in('check','propose'):
        ev=[json.loads(text(p)) for p in a[1:]]; reg=register()
        if a[0]=='propose': print(json.dumps(propose(ev,reg),indent=1,sort_keys=True)); return
        bad=compare(ev,reg); u=unresolved(reg)
        for x in u: print('unresolved (blocks publishing):',x)
        if bad: raise Bad('\n'.join(bad))
        print(f'{len(ev)} builds agree with the register; {len(u)} questions unresolved')
    elif a[0]=='gate':
        bad=gate(register())
        if bad: raise Bad('\n'.join(bad))
        print('approved for publishing')
    else: sys.exit(__doc__)
if __name__=='__main__':
    try: main(sys.argv[1:] or [''])
    except Bad as x: sys.exit(f'LICENCE CHECK FAILED\n{x}')
