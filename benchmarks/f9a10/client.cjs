// An independent Java client implementation (mineflayer) through FCN-S and directly, on the same real server:
// both must read the same world, talk, build, see each other, and rejoin with a warm cache.
//   NODE_PATH=<node_modules with mineflayer> node client.cjs FCNS_HOST:PORT DIRECT_HOST:PORT [bedrock HOST:PORT]
// The names m0x0 and m0x1 must be operators. With a third address Geyser is pinged over RakNet all the while.
const mineflayer=require('mineflayer'),dgram=require('dgram'),crypto=require('crypto')
const [,,A,B,R]=process.argv, sleep=ms=>new Promise(r=>setTimeout(r,ms)), res={ok:true,checks:{}}
const check=(n,v,d)=>{res.checks[n]=d===undefined?v:{ok:v,...d};if(!v)res.ok=false}
const join=(at,username)=>new Promise((ok,no)=>{const [host,port]=at.split(':'),t0=Date.now(),b=mineflayer.createBot({host,port:+port,username,auth:'offline',version:'1.21.11',viewDistance:8})
 b.problems=[];b.on('error',e=>{b.problems.push(''+e);no(e)});b.on('kicked',r=>{b.problems.push('kicked '+JSON.stringify(r));no(Error('kicked '+JSON.stringify(r)))});b.on('end',r=>{if(!b.leaving)b.problems.push('end '+r)})
 b.once('spawn',()=>{b.joinMs=Date.now()-t0;ok(b)});setTimeout(()=>no(Error('no spawn in 30 s')),30000).unref()})
const leave=async b=>{b.leaving=true;b.quit();await sleep(1500)}
const world=b=>{const m={};for(const {chunkX,chunkZ,column} of b.world.getColumns()){const h=crypto.createHash('sha256');for(let y=-64;y<320;y+=1)for(let x=0;x<16;x+=3)for(let z=0;z<16;z+=3)h.update(column.getBlockStateId({x,y,z})+',');m[chunkX+','+chunkZ]=h.digest('hex')}return m}
// a small test server needs a while: until both hold the area (view distance 8: 289 columns) and nothing new came for 3 s
const settle=async(...bs)=>{let last=-1,same=0;for(let i=0;i<120&&same<3;i++){await sleep(1000);const n=bs.map(b=>b.world.getColumns().length);same=n.every(x=>x>=200)&&''+n===last?same+1:0;last=''+n}}
let sent=0,pong=0,sock
if(R){const [h,p]=R.split(':');sock=dgram.createSocket('udp4');sock.on('message',m=>{if(m[0]===0x1c)pong++})
 const magic=Buffer.from('00ffff00fefefefefdfdfdfd12345678','hex');res.ping=setInterval(()=>{const b=Buffer.alloc(33);b[0]=1;b.writeBigInt64BE(BigInt(Date.now()),1);magic.copy(b,9);b.writeInt32BE(7,29);sock.send(b,+p,h);sent++},500)}
;(async()=>{
 const f=await join(A,'m0x0'),d=await join(B,'m0x1')
 f.chat('/gamemode creative @s');for(const b of[f,d])b.chat('/tp @s 8 120 8');await sleep(3000);await settle(f,d)
 // the world goes on living and changes reach the two at different times: a difference counts when it is still there 3 s later
 const cmp=async(n,a,b)=>{let k,bad=[],seen=[];for(let i=0;i<4;i++){const x=world(a),y=world(b);k=Object.keys(x).filter(c=>y[c]);const now=k.filter(c=>x[c]!==y[c]);bad=i?bad.filter(c=>now.includes(c)):now;seen.push(now.length);if(!bad.length)break;await sleep(1000)}
  const blocks=bad.slice(0,2).map(c=>{const [cx,cz]=c.split(',').map(Number),o=[],p=a.world.getColumn(cx,cz),q=b.world.getColumn(cx,cz);for(let y=-64;y<320;y++)for(let x=0;x<16;x++)for(let z=0;z<16;z++){const v={x,y,z},u=p.getBlockStateId(v),w=q.getBlockStateId(v);if(u!==w&&o.length<5)o.push([cx*16+x,y,cz*16+z,u,w])}return o})
  check(n,k.length>=200&&!bad.length,{columns:k.length,seen,blocks})}
 await cmp('same world',f,d); check('see each other',!!f.players.m0x1?.entity&&!!d.players.m0x0?.entity)
 let heard=0;d.on('messagestr',m=>{if(m.includes('ping-from-f'))heard++});f.on('messagestr',m=>{if(m.includes('ping-from-d'))heard++})
 f.chat('ping-from-f');d.chat('ping-from-d');await sleep(1500);check('chat both ways',heard>=2,{heard})
 f.chat('/fill 0 118 0 15 118 15 stone');f.chat('/setblock 4 119 4 gold_block');await sleep(1500)
 const at=(b,x,y,z)=>b.blockAt(new (require('vec3').Vec3)(x,y,z))?.name
 check('edits seen',at(f,4,119,4)==='gold_block'&&at(d,4,119,4)==='gold_block'&&at(f,9,118,9)==='stone')
 f.chat('/tp m0x0 4.5 119 6.5');await sleep(1500)
 try{await f.dig(f.blockAt(new (require('vec3').Vec3)(4,119,4)),true);await sleep(1000);check('player digs',at(d,4,119,4)==='air'&&at(f,4,119,4)==='air')}catch(e){check('player digs',false,{error:''+e})}
 for(const b of[f,d])b.chat('/tp @s 200 120 200');await sleep(3000);await settle(f,d);await cmp('same world after moving',f,d)
 for(const b of[f,d])b.chat('/tp @s 8 120 8');await sleep(3000);await settle(f,d)
 check('no protocol errors',!f.problems.length&&!d.problems.length,{f:f.problems,d:d.problems});await leave(f)
 const g=await join(A,'m0x0');g.chat('/tp m0x0 8 120 8');await sleep(3000);await settle(g,d);await cmp('same world after rejoin',g,d);res.joinMs=[f.joinMs,g.joinMs]
 g.chat('/fill 0 118 0 15 119 15 air');await sleep(500);check('rejoined player fine',!g.problems.length,{p:g.problems});await leave(g);await leave(d)
})().catch(e=>{res.ok=false;res.error=''+(e.stack||e)}).finally(async()=>{if(R){clearInterval(res.ping);await sleep(1000);check('Geyser answers all the while',sent>0&&pong>=sent*.98,{sent,pong})}delete res.ping;console.log(JSON.stringify(res,null,1));process.exit(res.ok?0:1)})
