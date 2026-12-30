#!/usr/bin/env python3
"""Technical evidence about hash/crc32's crc32_amd64.s in Go; see ../2026-12-30-crc32-origin.md. No legal conclusion is drawn here.

  crc32_origin.py constants            the seven constants, computed from the CRC-32 polynomial alone (no network, no other source)
  crc32_origin.py compare [DIR]        instruction by instruction: Go against the Linux kernel, and against independent code as a control.
                                       Sources are downloaded at fixed commits and checked against SHA256 (kept in DIR if given); none is stored here.
Both print JSON; record.json is the output of both."""
import difflib,hashlib,json,os,re,sys,urllib.request

# ---- constants. P(x) of CRC-32 (IEEE 802.3, ITU-T V.42): x^32+x^26+x^23+x^22+x^16+x^12+x^11+x^10+x^8+x^7+x^5+x^4+x^2+x+1
P=sum(1<<e for e in(32,26,23,22,16,12,11,10,8,7,5,4,2,1,0))
def mod(n):                       # x^n mod P(x)
    r=1
    for _ in range(n):
        r<<=1
        if r>>32: r^=P
    return r
def div(n):                       # floor(x^n / P(x))
    q,r=0,1<<n
    for i in range(n-32,-1,-1):
        if r>>(i+32)&1: r^=P<<i; q|=1<<i
    return q
def rev(v,bits): return int(f'{v:0{bits}b}'[::-1],2)
IN_GO={'r2r1+0':0x154442bd4,'r2r1+8':0x1c6e41596,'r4r3+0':0x1751997d0,'r4r3+8':0x0ccaa009e,'r5':0x163cd6124,'rupoly+0':0x1db710641,'rupoly+8':0x1f7011641}
def constants():
    # distance folded over: 4 blocks of 128 bits, 1 block, 64 bits; +-32 because each half of a block is folded separately
    f={'r2r1+0':('rev32(x^(4*128+32) mod P) << 1',rev(mod(4*128+32),32)<<1),'r2r1+8':('rev32(x^(4*128-32) mod P) << 1',rev(mod(4*128-32),32)<<1),
       'r4r3+0':('rev32(x^(128+32) mod P) << 1',rev(mod(128+32),32)<<1),'r4r3+8':('rev32(x^(128-32) mod P) << 1',rev(mod(128-32),32)<<1),
       'r5':('rev32(x^64 mod P) << 1',rev(mod(64),32)<<1),'rupoly+0':('rev33(P)',rev(P,33)),'rupoly+8':('rev33(floor(x^64 / P))',rev(div(64),33))}
    return {'polynomial':hex(P),'constants':[{'name':n,'formula':t,'computed':hex(v),'in_go':hex(IN_GO[n]),'equal':v==IN_GO[n]} for n,(t,v) in f.items()]}

# ---- comparison
GH='https://raw.githubusercontent.com/'
SRC={'kernel-2013':(GH+'torvalds/linux/78c37d191dd6899d8c219fee597a17d6e3c5d288/arch/x86/crypto/crc32-pclmul_asm.S','78c37d191dd6, first version'),
 'kernel-4.2':(GH+'torvalds/linux/v4.2/arch/x86/crypto/crc32-pclmul_asm.S','v4.2 (2015-08-30)'),
 'klauspost-2015':(GH+'klauspost/crc32/087e7dc1ce6a/crc32_amd64.s','the author\'s own package, first version with this code (2015-07-23)'),
 'go-2015':(GH+'golang/go/2027b00e63d9128eaba4a0164072380561c0fc9c/src/hash/crc32/crc32_amd64.s','2027b00e63d9, first version'),
 'go-1.27.5':(GH+'golang/go/go1.27.5/src/hash/crc32/crc32_amd64.s','go1.27.5'),
 'chromium':(GH+'chromium/chromium/CHROMIUM/third_party/zlib/crc32_simd.c','control: C, after the same Intel paper'),
 'intel-zlib':(GH+'jtkukunas/zlib/KUKUNAS/crc_folding.c','control: C, by the authors of the Intel paper'),
 'isa-l':(GH+'intel/isa-l/v2.31.0/crc/crc32_gzip_refl_by8.asm','control: Intel ISA-L, assembly')}
PIN=json.load(open(os.path.join(os.path.dirname(os.path.abspath(__file__)),'sources.json')))
def fetch(n,d):
    p=d and os.path.join(d,n)
    if p and os.path.exists(p): b=open(p,'rb').read()
    else:
        u=SRC[n][0].replace('CHROMIUM',PIN['chromium-commit']).replace('KUKUNAS',PIN['intel-zlib-commit'])
        b=urllib.request.urlopen(u,timeout=30).read()
        if p: os.makedirs(d,exist_ok=True); open(p,'wb').write(b)
    h=hashlib.sha256(b).hexdigest()
    if PIN['sha256'].get(n)!=h: sys.exit(f'{n}: sha256 is {h}, expected {PIN["sha256"].get(n)}')
    return b.decode()

LOAD={'movdqa','movdqu','movoa','movou','movaps','movups'}
def reg(a):
    a=a.strip().lower().lstrip('$%')
    if m:=re.fullmatch(r'(?:xmm|x)(\d+)',a): return 'x'+m[1]
    if m:=re.search(r'(r2r1|r4r3|rupoly|r5|mask32)',a): return '['+m[1]+']'
    if m:=re.fullmatch(r'(0x[0-9a-f]+|\d*)\((%rdi|si)\)',a): return f'[buf+{int(m[1] or "0",0)}]'
    if a in('rdi','si'): return 'buf'
    if a in('rsi','cx'): return 'len'
    return str(int(a,0)) if re.fullmatch(r'0x[0-9a-f]+|[1-9]\d*',a) else '0' if re.fullmatch('0+',a) else a
def norm(op,args):
    op=op.lower(); a=[reg(x) for x in args]
    if op in LOAD or op=='movq' and a[-1][0]=='x' and a[-1][1:].isdigit(): op='mov'
    op={'addq':'add','subq':'sub','cmpq':'cmp','movd':'movl','psrldq':'psrldq'}.get(op,op)
    if op=='cmp' and a[0]!='len': a.reverse()   # Go writes the operands of CMP the other way round
    return op if op[0]=='j' else ' '.join([op]+a)   # names of labels do not count
def kernel(s):
    s=s[s.index('crc32_pclmul_le_16',s.index('return %eax')+80):]; s=s[:s.index(chr(10)+chr(9)+'ret')]; s=re.sub(r'/\*.*?\*/','',s,flags=re.S)
    keep=[True]; out=[]; name={'BUF':'%rdi','LEN':'%rsi','CRC':'%edx','CONSTANT':'%xmm0'}
    for l in s.splitlines()[1:]:
        l=l.strip()
        if l.startswith('#ifdef __x86_64__'): keep.append(True); continue
        if l.startswith('#ifndef __x86_64__'): keep.append(False); continue
        if l=='#else': keep[-1]=not keep[-1]; continue
        if l=='#endif': keep.pop(); continue
        l=re.sub(r'\b(BUF|LEN|CRC|CONSTANT)\b',lambda m:name[m[1]],l)
        l=re.sub(r'^\w+:','',l).strip()
        if l and all(keep) and l[0]!='.':
            op,_,r=l.partition(' ') if ' ' in l else l.partition('\t'); out.append(norm(op,[x for x in re.split(r',',r) if x.strip()]))
    return out
def golang(s):
    s=s[re.search(r'TEXT ·ieee(CLMUL|SSE42)\(',s).start():]
    if 'avx512' in s.lower(): s=s[s.index('loopback64:'):]          # the 2015 path; what precedes it is the AVX-512 code of 2025
    s=re.sub(r'/\*.*?\*/','',s,flags=re.S); s=re.sub(r'//.*','',s); s=s.replace('BYTE $0x66; BYTE $0x0f; BYTE $0x3a;','PEXTRD $1, X1, AX')
    out=[]
    for l in s.splitlines():
        l=re.sub(r'^\w+:','',l).strip()
        if not l or l.startswith(('TEXT','BYTE','PCALIGN')): continue
        op,*r=l.split(None,1)
        out.append(norm(op,r[0].split(',') if r else []))
        if op=='RET': break
    return out
OPS={'clmulepi64':'pclmulqdq','xor':'pxor','and':'pand','srli_si128':'psrldq','slli_si128':'pslldq','loadu':'mov','load_':'mov','loadl':'mov','extract':'pextrd'}
def intrinsics(s,f):
    s=re.sub(r'/\*.*?\*/','',s[s.index(f):],flags=re.S); s=s[:s.index('\n}')]
    return [o for m in re.finditer(r'_mm_(\w+)',s) for k,o in OPS.items() if m[1].startswith(k)]
def isal(s): return [re.sub('^v?mov(dqa|dqu|aps|ups)$','mov',m[1].lower()) for m in re.finditer(r'^\s*(pclmulqdq|pxor|xorps|pand|psrldq|pslldq|pshufb|movdq[au]|pextrd|vmovdqu)\b',s[s.index('section .text'):],re.M|re.I)]
SIMD={'pclmulqdq','pxor','xorps','pand','psrldq','pslldq','pshufb','mov','pextrd'}
def simd(x): return [t.split()[0] for t in x if t.split()[0] in SIMD]
def run(a,b):
    m=difflib.SequenceMatcher(None,a,b,False); blocks=m.get_matching_blocks(); same=sum(x.size for x in blocks)
    return {'in_first':len(a),'in_second':len(b),'same_in_order':same,'longest_run':max(x.size for x in blocks)},m
def compare(d):
    t={n:fetch(n,d) for n in SRC}
    k13,k,g15,g=kernel(t['kernel-2013']),kernel(t['kernel-4.2']),golang(t['go-2015']),golang(t['go-1.27.5'])
    r={'sources':{n:{'what':SRC[n][1],'sha256':PIN['sha256'][n]} for n in SRC},'kernel_2013_equals_4.2':k13==k}
    s,m=run(k,g15); r['kernel-4.2 / go-2015, instructions with registers and operands']=s|{
        'only_in_kernel':[x for o,i,j,_,_ in m.get_opcodes() if o in('replace','delete') for x in k[i:j]],
        'only_in_go':[x for o,_,_,i,j in m.get_opcodes() if o in('replace','insert') for x in g15[i:j]]}
    # the part both files share since 2015, from the 64-byte loop on
    tail=g15[next(i for i,x in enumerate(g15) if x=='mov x1 x5'):]
    r['go-2015 / go-1.27.5, from the 64-byte loop on']=run(tail,g)[0]
    r['klauspost-2015 / go-2015']=run(golang(t['klauspost-2015']),g15)[0]
    c={'go-2015':simd(g15),'chromium':intrinsics(t['chromium'],'crc32_sse42_simd_(  /*'),'intel-zlib':intrinsics(t['intel-zlib'],'crc_fold_512to32('),'isa-l':isal(t['isa-l'])}
    r['kernel-4.2 against each, kind of SIMD instruction only']={n:run(simd(k),x)[0]|{'ratio':round(difflib.SequenceMatcher(None,simd(k),x,False).ratio(),3)} for n,x in c.items()}
    r['go-2015: register DI']=[x for x in g15 if re.search(r'\bdi\b',x)]
    return r
if __name__=='__main__':
    a=sys.argv[1:]
    if a[:1]==['constants']: r=constants(); print(json.dumps(r,indent=1)); sys.exit(not all(c['equal'] for c in r['constants']))
    if a[:1]==['compare']: print(json.dumps(compare(a[1] if a[1:] else None),indent=1))
    else: sys.exit(__doc__)
