//! Research transport: stream bytes as QUIC DATAGRAMs with sequence numbers; the receiver asks again (WANT)
//! for what is missing over a reliable stream and delivers strictly in order. QUIC still encrypts and paces.
use anyhow::{ensure, Result};
use quinn::{Connection, RecvStream, SendStream};
use std::{cell::RefCell, collections::BTreeMap, rc::Rc, time::Duration, time::Instant};
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::tcp::{OwnedReadHalf, OwnedWriteHalf};

const MAX_HELD: usize = 4096; // segments kept for re-request, about 5 MB
type Held = Rc<RefCell<BTreeMap<u64, (Vec<u8>, Instant)>>>;
fn packet(seq: u64, d: &[u8]) -> Vec<u8> { let mut p = seq.to_be_bytes().to_vec(); p.extend_from_slice(d); p }

async fn source(c: &Connection, mut r: OwnedReadHalf, held: Held) -> Result<()> {
    let mut seq = 0u64;
    loop {
        while held.borrow().len() >= MAX_HELD { tokio::time::sleep(Duration::from_millis(5)).await; }
        let max = c.max_datagram_size().unwrap_or(1100).min(1400) - 8;
        let mut buf = vec![0; max];
        let n = r.read(&mut buf).await?;
        buf.truncate(n); // an empty segment marks the end
        held.borrow_mut().insert(seq, (buf.clone(), Instant::now()));
        c.send_datagram_wait(packet(seq, &buf).into()).await?;
        seq += 1;
        if n == 0 { return Ok(()) }
    }
}
/// Reads WANT reports [next u64][count u16][missing u64...] and resends.
async fn repair(c: &Connection, mut r: RecvStream, held: Held) -> Result<()> {
    loop {
        let Ok(next) = r.read_u64().await else { return Ok(()) };
        let n = r.read_u16().await?;
        ensure!(n <= 256, "want list too long");
        let mut want = Vec::new();
        for _ in 0..n { want.push(r.read_u64().await?); }
        let (rtt, now) = (c.rtt(), Instant::now());
        let mut send = Vec::new();
        {
            let mut h = held.borrow_mut();
            *h = h.split_off(&next);
            for (&s, (d, at)) in h.iter_mut() {
                let asked = want.contains(&s);
                // asked for, or never reported missing but long unacknowledged (tail loss)
                if (asked && now - *at > rtt + rtt / 4) || now - *at > rtt * 3 + Duration::from_millis(100) { *at = now; send.push(packet(s, d)); }
                if send.len() >= 256 { break }
            }
        }
        for p in send { c.send_datagram_wait(p.into()).await?; }
    }
}
/// Receives datagrams, writes them to the local side in order, reports gaps every 20 ms.
async fn sink(c: &Connection, mut w: OwnedWriteHalf, mut report: SendStream) -> Result<()> {
    let (mut next, mut pending, mut done) = (0u64, BTreeMap::new(), false);
    let mut tick = tokio::time::interval(Duration::from_millis(20));
    loop {
        tokio::select! {
            d = c.read_datagram() => {
                let Ok(d) = d else { return Ok(()) };
                if d.len() < 8 { continue } // kick probe
                let s = u64::from_be_bytes(d[..8].try_into().unwrap());
                if s >= next && s < next + 2 * MAX_HELD as u64 { pending.insert(s, d.slice(8..)); }
                while let Some(b) = pending.remove(&next) {
                    next += 1;
                    if b.is_empty() { done = true; w.shutdown().await?; } else if !done { w.write_all(&b).await?; }
                }
            }
            _ = tick.tick() => {
                let max = pending.keys().next_back().copied().unwrap_or(next);
                let want: Vec<u64> = (next..max).filter(|s| !pending.contains_key(s)).take(256).collect();
                let mut m = next.to_be_bytes().to_vec();
                m.extend((want.len() as u16).to_be_bytes());
                for s in want { m.extend(s.to_be_bytes()); }
                if report.write_all(&m).await.is_err() { return Ok(()) }
            }
        }
    }
}
pub async fn run(c: &Connection, local: tokio::net::TcpStream, tx: SendStream, rx: RecvStream) -> Result<()> {
    let (r, w) = local.into_split();
    let held: Held = Default::default();
    // ends when the peer closes the connection; repair must outlive the local EOF
    tokio::select! {
        x = async { tokio::try_join!(source(c, r, held.clone()), repair(c, rx, held.clone())) } => { x?; }
        x = sink(c, w, tx) => { x?; }
    }
    Ok(())
}
