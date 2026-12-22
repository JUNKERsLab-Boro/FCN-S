//! Parity split over three QUIC streams: two halves and their XOR; any two rebuild a block.
//! Trades 50% more bytes for not waiting on the slowest stream. Encryption is QUIC's TLS only.
use crate::{R, W};
use anyhow::{ensure, Result};
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::sync::mpsc;

const BLOCK: usize = 8192;

pub fn split(d: &[u8]) -> [Vec<u8>; 3] {
    let h = d.len().div_ceil(2);
    let (a, mut b) = (d[..h].to_vec(), d[h..].to_vec());
    b.resize(h, 0);
    let p = a.iter().zip(&b).map(|(x, y)| x ^ y).collect();
    [a, b, p]
}
pub fn join(len: usize, s: &[Option<Vec<u8>>; 3]) -> Vec<u8> {
    let xor = |x: &Vec<u8>, y: &Vec<u8>| x.iter().zip(y).map(|(x, y)| x ^ y).collect::<Vec<u8>>();
    let mut a = s[0].clone().unwrap_or_else(|| xor(s[1].as_ref().unwrap(), s[2].as_ref().unwrap()));
    let b = s[1].clone().unwrap_or_else(|| xor(&a, s[2].as_ref().unwrap()));
    a.extend(b);
    a.truncate(len);
    a
}
pub async fn send(mut r: R, mut w: [W; 3]) -> Result<()> {
    let mut buf = vec![0; BLOCK];
    loop {
        let n = r.read(&mut buf).await?;
        if n == 0 { break }
        let msgs = split(&buf[..n]).map(|s| [&(n as u16).to_be_bytes()[..], &s].concat());
        let [a, b, c] = &mut w;
        tokio::try_join!(a.write_all(&msgs[0]), b.write_all(&msgs[1]), c.write_all(&msgs[2]))?;
    }
    for s in &mut w { s.shutdown().await?; }
    Ok(())
}
pub async fn recv(r: [R; 3], mut w: W) -> Result<()> {
    let mut rx = r.map(|mut r| {
        let (tx, rx) = mpsc::channel::<(usize, Vec<u8>)>(64);
        tokio::task::spawn_local(async move {
            while let Ok(len) = r.read_u16().await {
                let len = len as usize;
                if len == 0 || len > BLOCK { break }
                let mut s = vec![0; len.div_ceil(2)];
                if r.read_exact(&mut s).await.is_err() || tx.send((len, s)).await.is_err() { break }
            }
        });
        rx
    });
    let (mut next, mut seen, mut dead, mut len) = (0u64, [0u64; 3], [false; 3], 0);
    let mut held: [Option<Vec<u8>>; 3] = Default::default();
    loop {
        if held.iter().flatten().count() >= 2 {
            w.write_all(&join(len, &held)).await?;
            w.flush().await?;
            held = Default::default();
            next += 1;
            continue;
        }
        if (0..3).filter(|&i| held[i].is_some() || !dead[i]).count() < 2 { break }
        let [a, b, c] = &mut rx;
        let (i, m) = tokio::select! {
            m = a.recv(), if !dead[0] && held[0].is_none() => (0, m),
            m = b.recv(), if !dead[1] && held[1].is_none() => (1, m),
            m = c.recv(), if !dead[2] && held[2].is_none() => (2, m),
        };
        let Some((n, s)) = m else { dead[i] = true; continue };
        if seen[i] == next {
            ensure!(held.iter().all(Option::is_none) || n == len, "shard length mismatch");
            len = n;
            held[i] = Some(s);
        }
        seen[i] += 1;
    }
    w.shutdown().await?;
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn any_two_shards_rebuild() {
        for n in [1, 2, 7, 8192] {
            let d: Vec<u8> = (0..n).map(|i| (i * 31 % 251) as u8).collect();
            for lost in 0..3 {
                let mut s = split(&d).map(Some);
                s[lost] = None;
                assert_eq!(join(n, &s), d, "len {n} lost {lost}");
            }
        }
    }
}
