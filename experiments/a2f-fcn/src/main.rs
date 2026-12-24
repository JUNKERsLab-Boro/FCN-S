//! TCP sidecar: client listens for the FCN-S Gateway, server dials the FCN-S Origin.
//! `--crypto none` is for isolated lab networks only.
mod cc;
mod ctl;
mod dg;
mod orig;
mod par;
mod record;

use anyhow::{bail, ensure, Context, Result};
use record::{Half, MAX_BODY, MAX_PLAIN};
use std::{net::SocketAddr, sync::Arc, time::Duration};
use tokio::io::{AsyncRead, AsyncReadExt, AsyncWrite, AsyncWriteExt};
use tokio::net::{TcpListener, TcpStream};
use tokio_kcp::{KcpConfig, KcpListener, KcpNoDelayConfig, KcpStream};

type R = Box<dyn AsyncRead + Unpin + Send>;
type W = Box<dyn AsyncWrite + Unpin + Send>;
const NOISE: &str = "Noise_NNpsk0_25519_ChaChaPoly_SHA256";
const HS_TIMEOUT: Duration = Duration::from_secs(20);
const MAX_SESSIONS: usize = 256;
const MUX_STREAM_WINDOW: u64 = 256 * 1024;

#[derive(Clone)]
struct Cfg { server: bool, listen: SocketAddr, connect: SocketAddr, transport: String, psk: Option<[u8; 32]>, orig: bool, cert: String, cc: cc::Mode, window: Option<u32>, kick: bool, frames: bool, dynq: bool, th: cc::Th, bind: SocketAddr, mux: bool, group: bool, prio: Option<SocketAddr>, idle: u64 }

fn split<S: AsyncRead + AsyncWrite + Send + 'static>(s: S) -> (R, W) { let (r, w) = tokio::io::split(s); (Box::new(r), Box::new(w)) }
fn tcp(s: TcpStream, window: Option<u32>) -> (R, W) {
    let _ = s.set_nodelay(true);
    // a bounded queue keeps backpressure at the application, where FCN-S can still reorder Keep Alive
    if let Some(n) = window { let k = socket2::SockRef::from(&s); let _ = k.set_send_buffer_size(n as usize); let _ = k.set_recv_buffer_size(n as usize); }
    split(s)
}
fn kcp_cfg() -> KcpConfig { KcpConfig { nodelay: KcpNoDelayConfig::fastest(), wnd_size: (512, 512), stream: true, ..Default::default() } }
fn quic_transport(cfg: &Cfg, bonus: &cc::Bonus) -> Arc<quinn::TransportConfig> {
    let mut t = quinn::TransportConfig::default();
    t.congestion_controller_factory(Arc::new(cc::Factory { mode: cfg.cc, th: cfg.th, bonus: bonus.clone() }));
    if let Some(n) = cfg.window { t.send_window(n.into()); t.stream_receive_window(n.into()); }
    // netem on lo queues and drops a GSO batch as one packet: lab runs under netem turn GSO off
    if std::env::var_os("A2F_NO_GSO").is_some() { t.enable_segmentation_offload(false); }
    t.keep_alive_interval(Some(Duration::from_secs(5)));
    // how long a vanished peer (killed, not shut down) keeps its sessions; outages shorter than this survive
    t.max_idle_timeout(Some(Duration::from_secs(cfg.idle).try_into().expect("--idle")));
    // quinn's default of 100 streams would stall the 101st TCP connection of a shared --mux connection
    // quinn's send window (10 MB, unsent data included) is per connection: a few streams fill it
    // and the others starve. Give every stream its own share; memory is bounded by the product.
    if cfg.mux && cfg.window.is_none() {
        t.max_concurrent_bidi_streams(quinn::VarInt::from_u32(2 * MAX_SESSIONS as u32));
        t.stream_receive_window((MUX_STREAM_WINDOW as u32).into());
        t.send_window(2 * MAX_SESSIONS as u64 * MUX_STREAM_WINDOW);
    } else if cfg.mux { t.max_concurrent_bidi_streams(quinn::VarInt::from_u32(2 * MAX_SESSIONS as u32)); }
    Arc::new(t)
}
async fn send_msg(w: &mut W, m: &[u8]) -> Result<()> { w.write_all(&(m.len() as u16).to_be_bytes()).await?; w.write_all(m).await?; w.flush().await?; Ok(()) }
async fn recv_msg(r: &mut R) -> Result<Vec<u8>> {
    let n = r.read_u16().await? as usize; ensure!(n <= 128, "handshake message too long");
    let mut m = vec![0; n]; r.read_exact(&mut m).await?; Ok(m)
}
/// Noise NNpsk0: mutual proof of the pre-shared key plus ephemeral X25519. Returns (tx, rx).
async fn handshake(r: &mut R, w: &mut W, psk: &[u8; 32], server: bool) -> Result<(Half, Half)> {
    let b = snow::Builder::new(NOISE.parse()?).psk(0, psk);
    let mut hs = if server { b.build_responder()? } else { b.build_initiator()? };
    let (mut out, mut tmp) = ([0u8; 128], [0u8; 128]);
    if server {
        hs.read_message(&recv_msg(r).await?, &mut tmp)?;
        let n = hs.write_message(&[], &mut out)?; send_msg(w, &out[..n]).await?;
    } else {
        let n = hs.write_message(&[], &mut out)?; send_msg(w, &out[..n]).await?;
        hs.read_message(&recv_msg(r).await?, &mut tmp)?;
    }
    let (a, b) = hs.dangerously_get_raw_split(); // a: initiator to responder
    Ok(if server { (Half::new(&b), Half::new(&a)) } else { (Half::new(&a), Half::new(&b)) })
}
enum Seal { Fcn(Half), Orig(orig::Tx) }
enum Open { Fcn(Half), Orig(orig::Rx) }
async fn sealing(mut r: R, mut w: W, mut h: Seal) -> Result<()> {
    let (mut buf, mut out) = (vec![0; MAX_PLAIN], Vec::new());
    loop {
        let n = r.read(&mut buf).await?;
        if n == 0 { break }
        out.clear();
        match &mut h { Seal::Fcn(h) => h.seal(&buf[..n], &mut out), Seal::Orig(t) => t.seal(&buf[..n], &mut out)? }
        w.write_all(&out).await?; w.flush().await?;
    }
    w.shutdown().await?; Ok(())
}
async fn opening(mut r: R, mut w: W, mut h: Open) -> Result<()> {
    let mut rec = Vec::with_capacity(MAX_BODY);
    loop {
        let n = match r.read_u32().await { Ok(n) => n as usize, Err(e) if e.kind() == std::io::ErrorKind::UnexpectedEof => break, Err(e) => return Err(e.into()) };
        ensure!(n <= MAX_BODY + 128, "record too long"); // upstream packets carry up to 64 bytes more
        rec.resize(n, 0); r.read_exact(&mut rec).await?;
        let p = match &mut h { Open::Fcn(h) => h.open(&rec)?, Open::Orig(o) => o.open(&rec)? };
        if let Some(p) = p { w.write_all(&p).await?; w.flush().await?; }
    }
    w.shutdown().await?; Ok(())
}
async fn plain(mut r: R, mut w: W) -> Result<()> {
    let mut buf = vec![0; MAX_PLAIN];
    loop {
        let n = r.read(&mut buf).await?;
        if n == 0 { break }
        w.write_all(&buf[..n]).await?; w.flush().await?;
    }
    w.shutdown().await?; Ok(())
}
/// local is the FCN-S side, (nr, nw) the network side.
async fn session(local: TcpStream, mut nr: R, mut nw: W, cfg: Cfg) -> Result<()> {
    let (lr, lw) = tcp(local, cfg.window.or(cfg.dynq.then_some(65536)));
    match cfg.psk {
        None => { tokio::try_join!(plain(lr, nw), plain(nr, lw))?; }
        Some(psk) if cfg.orig => {
            let (tx, rx) = orig::pair(psk);
            tokio::try_join!(sealing(lr, nw, Seal::Orig(tx)), opening(nr, lw, Open::Orig(rx)))?;
        }
        Some(psk) => {
            let (tx, rx) = tokio::time::timeout(HS_TIMEOUT, handshake(&mut nr, &mut nw, &psk, cfg.server)).await.context("handshake timeout")??;
            tokio::try_join!(sealing(lr, nw, Seal::Fcn(tx)), opening(nr, lw, Open::Fcn(rx)))?;
        }
    }
    Ok(())
}

async fn parity(local: TcpStream, r: Vec<R>, w: Vec<W>, cfg: &Cfg) -> Result<()> {
    ensure!(cfg.psk.is_none(), "quicpar takes --crypto none");
    let (lr, lw) = tcp(local, cfg.window);
    let (Ok(r), Ok(w)) = (<[R; 3]>::try_from(r), <[W; 3]>::try_from(w)) else { bail!("need three streams") };
    tokio::try_join!(par::send(lr, w), par::recv(r, lw))?;
    Ok(())
}
/// Dropping a QUIC connection discards unacknowledged tail bytes; wait for the peer to close first.
async fn linger(c: &quinn::Connection) { let _ = tokio::time::timeout(Duration::from_secs(5), c.closed()).await; }

fn helpers(c: &quinn::Connection, cfg: &Cfg, bonus: cc::Bonus) {
    if cfg.kick { tokio::task::spawn_local(cc::kick(c.clone(), bonus)); }
    if cfg.dynq { tokio::task::spawn_local(cc::dynamic_queue(c.clone())); }
}

/// --mux: every TCP connection is one stream of a QUIC connection; streams of the priority port
/// are sent first. Stream prefix: one class byte (0 bulk, 1 priority). One QUIC connection is
/// shared by all, or with --group one per 8-byte tag that starts each TCP connection (the two of
/// one player; see Gateway.MuxTag).
async fn mux_client(cfg: Cfg, ep: quinn::Endpoint, cc: quinn::ClientConfig) -> Result<()> {
    type Slot = std::rc::Rc<tokio::sync::Mutex<Option<quinn::Connection>>>;
    let bulk = TcpListener::bind(cfg.listen).await?;
    let prio = TcpListener::bind(cfg.prio.context("--mux needs --prio-listen")?).await?;
    let slots = std::rc::Rc::new(std::cell::RefCell::new(std::collections::HashMap::<u64, Slot>::new()));
    let limit = Arc::new(tokio::sync::Semaphore::new(2 * MAX_SESSIONS));
    loop {
        let (mut local, class) = tokio::select! { c = bulk.accept() => (c?.0, 0u8), c = prio.accept() => (c?.0, 1u8) };
        let permit = limit.clone().acquire_owned().await?;
        let (cfg, ep, mut cc, slots) = (cfg.clone(), ep.clone(), cc.clone(), slots.clone());
        tokio::task::spawn_local(async move {
            let _permit = permit;
            let run = async {
                let tag = if cfg.group { tokio::time::timeout(HS_TIMEOUT, local.read_u64()).await.context("tag timeout")?? } else { 0 };
                let slot = slots.borrow_mut().entry(tag).or_default().clone();
                let r = async {
                    let conn = {
                        let mut held = slot.lock().await;
                        match held.as_ref().filter(|c| c.close_reason().is_none()) {
                            Some(c) => c.clone(),
                            None => {
                                // a controller bonus (kick) belongs to one connection
                                let bonus = cc::Bonus::default();
                                cc.transport_config(quic_transport(&cfg, &bonus));
                                let c = ep.connect_with(cc, cfg.connect, "a2f-fcn")?.await?;
                                helpers(&c, &cfg, bonus);
                                held.insert(c).clone()
                            }
                        }
                    };
                    let (mut w, r) = conn.open_bi().await?;
                    w.set_priority(class.into())?;
                    w.write_all(&[class]).await?;
                    session(local, Box::new(r), Box::new(w), cfg.clone()).await
                }
                .await;
                // the last user of a player's connection lets it go, after time to deliver the tail
                // shortcut: fixed 5 s linger; wait for stream acknowledgement if tails are ever lost
                if cfg.group && std::rc::Rc::strong_count(&slot) == 2 {
                    slots.borrow_mut().remove(&tag);
                    tokio::time::sleep(Duration::from_secs(5)).await;
                }
                r
            };
            if let Err(e) = run.await { eprintln!("session: {e:#}") }
        });
    }
}
async fn mux_server(conn: quinn::Connection, cfg: Cfg) -> Result<()> {
    loop {
        let (w, mut r) = conn.accept_bi().await?;
        let cfg = cfg.clone();
        tokio::task::spawn_local(async move {
            let run = async {
                let class = r.read_u8().await?;
                let to = match class { 0 => cfg.connect, 1 => cfg.prio.context("--mux needs --prio-connect")?, c => bail!("unknown stream class {c}") };
                w.set_priority(class.into())?;
                let local = TcpStream::connect(to).await?;
                session(local, Box::new(r), Box::new(w), cfg).await
            };
            if let Err(e) = run.await { eprintln!("session: {e:#}") }
        });
    }
}

async fn client(cfg: Cfg) -> Result<()> {
    let l = TcpListener::bind(cfg.listen).await?;
    let quic = if cfg.transport.starts_with("quic") {
        let mut roots = rustls::RootCertStore::empty();
        roots.add(std::fs::read(&cfg.cert).context("read server certificate")?.into())?;
        let cc = quinn::ClientConfig::with_root_certificates(Arc::new(roots))?;
        let ep = quinn::Endpoint::client(cfg.bind)?;
        ENDPOINT.with(|e| *e.borrow_mut() = Some(ep.clone()));
        Some((ep, cc))
    } else { None };
    if cfg.mux {
        ensure!(cfg.transport == "quic", "--mux takes --transport quic");
        drop(l);
        let (ep, cc) = quic.context("no endpoint")?;
        return mux_client(cfg, ep, cc).await;
    }
    let limit = Arc::new(tokio::sync::Semaphore::new(MAX_SESSIONS));
    loop {
        let (local, _) = l.accept().await?;
        let permit = limit.clone().acquire_owned().await?;
        let (cfg, quic) = (cfg.clone(), quic.clone());
        tokio::task::spawn_local(async move {
            let _permit = permit;
            let run = async {
                match cfg.transport.as_str() {
                    "tcp" => { let (r, w) = tcp(TcpStream::connect(cfg.connect).await?, None); session(local, r, w, cfg).await }
                    "kcp" => { let (r, w) = split(KcpStream::connect(&kcp_cfg(), cfg.connect).await?); session(local, r, w, cfg).await }
                    "quic" => {
                        let (ep, mut cc) = quic.context("no endpoint")?;
                        let bonus = cc::Bonus::default();
                        cc.transport_config(quic_transport(&cfg, &bonus));
                        let conn = ep.connect_with(cc, cfg.connect, "a2f-fcn")?.await?;
                        helpers(&conn, &cfg, bonus);
                        let (mut w, r) = conn.open_bi().await?;
                        if cfg.frames {
                            ensure!(cfg.psk.is_none(), "--frames takes --crypto none");
                            let (mut lr, lw) = local.into_split();
                            let up = async { tokio::io::copy(&mut lr, &mut w).await?; w.finish()?; anyhow::Ok(()) };
                            let down = async { let c2 = conn.accept_uni().await?; ctl::merge(r, c2, lw).await };
                            tokio::try_join!(up, down)?;
                        } else {
                            session(local, Box::new(r), Box::new(w), cfg).await?;
                        }
                        linger(&conn).await;
                        Ok(())
                    }
                    "quicdg" => {
                        let (ep, mut cc) = quic.context("no endpoint")?;
                        let bonus = cc::Bonus::default();
                        cc.transport_config(quic_transport(&cfg, &bonus));
                        let conn = ep.connect_with(cc, cfg.connect, "a2f-fcn")?.await?;
                        helpers(&conn, &cfg, bonus);
                        let (mut w, r) = conn.open_bi().await?;
                        w.write_all(&[1]).await?; // makes the stream visible to the peer
                        dg::run(&conn, local, w, r).await
                    }
                    "quicpar" => {
                        let (ep, mut cc) = quic.context("no endpoint")?;
                        let bonus = cc::Bonus::default();
                        cc.transport_config(quic_transport(&cfg, &bonus));
                        let conn = ep.connect_with(cc, cfg.connect, "a2f-fcn")?.await?;
                        let (mut r, mut w): (Vec<R>, Vec<W>) = (vec![], vec![]);
                        for _ in 0..3 { let (s, x) = conn.open_bi().await?; w.push(Box::new(s)); r.push(Box::new(x)); }
                        parity(local, r, w, &cfg).await?;
                        linger(&conn).await;
                        Ok(())
                    }
                    t => bail!("unknown transport {t}"),
                }
            };
            if let Err(e) = run.await { eprintln!("session: {e:#}") }
        });
    }
}

async fn server(cfg: Cfg) -> Result<()> {
    let limit = Arc::new(tokio::sync::Semaphore::new(MAX_SESSIONS));
    macro_rules! serve {
        ($permit:ident, $r:ident, $w:ident) => {{
            let cfg = cfg.clone();
            tokio::task::spawn_local(async move {
                let _permit = $permit;
                let run = async { let local = TcpStream::connect(cfg.connect).await?; session(local, $r, $w, cfg).await };
                if let Err(e) = run.await { eprintln!("session: {e:#}") }
            });
        }};
    }
    match cfg.transport.as_str() {
        "tcp" => {
            let l = TcpListener::bind(cfg.listen).await?;
            loop { let (s, _) = l.accept().await?; let p = limit.clone().acquire_owned().await?; let (r, w) = tcp(s, None); serve!(p, r, w) }
        }
        "kcp" => {
            let mut l = KcpListener::bind(kcp_cfg(), cfg.listen).await?;
            loop { let (s, _) = l.accept().await?; let p = limit.clone().acquire_owned().await?; let (r, w) = split(s); serve!(p, r, w) }
        }
        "quic" | "quicpar" | "quicdg" => {
            let ck = rcgen::generate_simple_self_signed(vec!["a2f-fcn".into()])?;
            std::fs::write(&cfg.cert, ck.cert.der())?;
            let key = rustls::pki_types::PrivateKeyDer::Pkcs8(ck.key_pair.serialize_der().into());
            let sc = quinn::ServerConfig::with_single_cert(vec![ck.cert.der().clone()], key)?;
            let ep = quinn::Endpoint::server(sc.clone(), cfg.listen)?;
            ENDPOINT.with(|e| *e.borrow_mut() = Some(ep.clone()));
            while let Some(inc) = ep.accept().await {
                let p = limit.clone().acquire_owned().await?;
                let cfg = cfg.clone();
                let mut sc = sc.clone();
                let bonus = cc::Bonus::default();
                sc.transport_config(quic_transport(&cfg, &bonus));
                tokio::task::spawn_local(async move {
                    let _permit = p;
                    let run = async {
                        let conn = inc.accept_with(Arc::new(sc))?.await?;
                        helpers(&conn, &cfg, bonus);
                        if cfg.mux { return mux_server(conn, cfg).await; }
                        if cfg.transport == "quicdg" {
                            let (w, mut r) = conn.accept_bi().await?;
                            r.read_u8().await?;
                            let local = TcpStream::connect(cfg.connect).await?;
                            return dg::run(&conn, local, w, r).await;
                        }
                        if cfg.transport == "quicpar" {
                            let (mut r, mut w): (Vec<R>, Vec<W>) = (vec![], vec![]);
                            for _ in 0..3 { let (s, x) = conn.accept_bi().await?; w.push(Box::new(s)); r.push(Box::new(x)); }
                            let local = TcpStream::connect(cfg.connect).await?;
                            parity(local, r, w, &cfg).await?;
                        } else {
                            let (w, r) = conn.accept_bi().await?;
                            let local = TcpStream::connect(cfg.connect).await?;
                            if cfg.frames {
                                let (lr, mut lw) = local.into_split();
                                let mut r = r;
                                let up = async { tokio::io::copy(&mut r, &mut lw).await?; lw.shutdown().await?; anyhow::Ok(()) };
                                let down = async { let c2 = conn.open_uni().await?; ctl::split(lr, w, c2).await };
                                tokio::try_join!(up, down)?;
                            } else {
                                session(local, Box::new(r), Box::new(w), cfg).await?;
                            }
                        }
                        linger(&conn).await;
                        anyhow::Ok(())
                    };
                    if let Err(e) = run.await { eprintln!("session: {e:#}") }
                });
            }
            Ok(())
        }
        t => bail!("unknown transport {t}"),
    }
}

// Single thread: upstream's A2FSender holds a ThreadRng and is not Send; all variants run alike.
#[tokio::main(flavor = "current_thread")]
async fn main() -> Result<()> {
    tokio::task::LocalSet::new().run_until(async {
        let mut term = tokio::signal::unix::signal(tokio::signal::unix::SignalKind::terminate())?;
        let mut int = tokio::signal::unix::signal(tokio::signal::unix::SignalKind::interrupt())?;
        tokio::select! { r = run() => return r, _ = term.recv() => {}, _ = int.recv() => {} }
        // tell the peer, so it frees the sessions now instead of after the idle timeout
        if let Some(ep) = ENDPOINT.with(|e| e.borrow_mut().take()) {
            ep.close(0u32.into(), b"shutdown");
            let _ = tokio::time::timeout(Duration::from_secs(2), ep.wait_idle()).await;
        }
        Ok(())
    }).await
}
thread_local! { static ENDPOINT: std::cell::RefCell<Option<quinn::Endpoint>> = const { std::cell::RefCell::new(None) }; }

async fn run() -> Result<()> {
    let a: Vec<String> = std::env::args().skip(1).collect();
    let get = |k: &str| a.iter().position(|x| x == k).and_then(|i| a.get(i + 1)).cloned();
    let usage = "usage: a2f-fcn client|server --listen A --connect B --transport tcp|quic|quicpar|quicdg|kcp --crypto none|a2f|orig [--psk-file F] [--cert F] [--cc cubic|bbr|newreno|adaptive|bbr-reset] [--window KiB] [--kick] [--frames] [--dyn] [--adapt LOW,HIGH,COUNT] [--idle SECS (QUIC, 90)] [--bind IP:PORT (QUIC client source)] [--mux --prio-listen|--prio-connect ADDR [--group (client)]]";
    let server_mode = match a.first().map(String::as_str) { Some("server") => true, Some("client") => false, _ => bail!(usage) };
    let crypto = get("--crypto").context(usage)?;
    let psk = match crypto.as_str() {
        "none" => None,
        "a2f" | "orig" => Some(<[u8; 32]>::try_from(std::fs::read(get("--psk-file").context(usage)?)?.get(..32).context("psk file under 32 bytes")?)?),
        _ => bail!(usage),
    };
    let cfg = Cfg {
        server: server_mode,
        listen: get("--listen").context(usage)?.parse()?,
        connect: get("--connect").context(usage)?.parse()?,
        transport: get("--transport").context(usage)?,
        psk,
        orig: crypto == "orig",
        cc: match get("--cc").as_deref() { None | Some("cubic") => cc::Mode::Cubic, Some("bbr") => cc::Mode::Bbr, Some("newreno") => cc::Mode::NewReno, Some("adaptive") => cc::Mode::Adaptive, Some("bbr-reset") => cc::Mode::BbrReset, _ => bail!(usage) },
        kick: a.iter().any(|x| x == "--kick"),
        th: get("--adapt").map(|v| v.parse()).transpose()?.unwrap_or_default(),
        frames: a.iter().any(|x| x == "--frames"),
        dynq: a.iter().any(|x| x == "--dyn"),
        window: get("--window").map(|v| v.parse::<u32>().map(|k| k * 1024)).transpose()?,
        idle: get("--idle").map(|v| v.parse()).transpose()?.unwrap_or(90),
        bind: get("--bind").unwrap_or_else(|| "0.0.0.0:0".into()).parse()?,
        mux: a.iter().any(|x| x == "--mux"),
        group: a.iter().any(|x| x == "--group"),
        prio: get(if server_mode { "--prio-connect" } else { "--prio-listen" }).map(|v| v.parse()).transpose()?,
        cert: get("--cert").unwrap_or_else(|| "quic-cert.der".into()),
    };
    if server_mode { server(cfg).await } else { client(cfg).await }
}
