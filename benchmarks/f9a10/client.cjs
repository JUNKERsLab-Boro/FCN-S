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
let sent=0,pong=0,sock
if(R){const [h,p]=R.split(':');sock=dgram.createSocket('udp4');sock.on('message',m=>{if(m[0]===0x1c)pong++})
 const magic=Buffer.from('00ffff00fefefefefdfdfdfd12345678','hex');res.ping=setInterval(()=>{const b=Buffer.alloc(33);b[0]=1;b.writeBigInt64BE(BigInt(Date.now()),1);magic.copy(b,9);b.writeInt32BE(7,29);sock.send(b,+p,h);sent++},500)}
;(async()=>{
 const f=await join(A,'m0x0'),d=await join(B,'m0x1')
 f.chat('/gamemode creative @a');f.chat('/tp @a 8 120 8');await sleep(12000)
 const cmp=(n)=>{const a=world(f),b=world(d),k=Object.keys(a).filter(x=>b[x]),bad=k.filter(x=>a[x]!==b[x]);check(n,k.length>=200&&!bad.length,{columns:k.length,different:bad.length})}
 cmp('same world'); check('see each other',!!f.players.m0x1?.entity&&!!d.players.m0x0?.entity)
 let heard=0;d.on('messagestr',m=>{if(m.includes('ping-from-f'))heard++});f.on('messagestr',m=>{if(m.includes('ping-from-d'))heard++})
 f.chat('ping-from-f');d.chat('ping-from-d');await sleep(1500);check('chat both ways',heard>=2,{heard})
 f.chat('/fill 0 118 0 15 118 15 stone');f.chat('/setblock 4 119 4 gold_block');await sleep(1500)
 const at=(b,x,y,z)=>b.blockAt(new (require('vec3').Vec3)(x,y,z))?.name
 check('edits seen',at(f,4,119,4)==='gold_block'&&at(d,4,119,4)==='gold_block'&&at(f,9,118,9)==='stone')
 f.chat('/tp m0x0 4.5 119 6.5');await sleep(1500)
 try{await f.dig(f.blockAt(new (require('vec3').Vec3)(4,119,4)),true);await sleep(1000);check('player digs',at(d,4,119,4)==='air'&&at(f,4,119,4)==='air')}catch(e){check('player digs',false,{error:''+e})}
 f.chat('/tp @a 300 120 300');await sleep(9000);cmp('same world after moving')
 f.chat('/tp @a 8 120 8');await sleep(9000)
 check('no protocol errors',!f.problems.length&&!d.problems.length,{f:f.problems,d:d.problems});await leave(f)
 const g=await join(A,'m0x0');g.chat('/tp m0x0 8 120 8');await sleep(9000);const a=world(g),b=world(d),k=Object.keys(a).filter(x=>b[x]);check('same world after rejoin',k.length>=200&&k.every(x=>a[x]===b[x]),{columns:k.length,joinMs:g.joinMs,firstJoinMs:f.joinMs})
 g.chat('/fill 0 118 0 15 119 15 air');await sleep(500);check('rejoined player fine',!g.problems.length,{p:g.problems});await leave(g);await leave(d)
})().catch(e=>{res.ok=false;res.error=''+(e.stack||e)}).finally(async()=>{if(R){clearInterval(res.ping);await sleep(1000);check('Geyser answers all the while',sent>0&&pong>=sent*.98,{sent,pong})}delete res.ping;console.log(JSON.stringify(res,null,1));process.exit(res.ok?0:1)})
