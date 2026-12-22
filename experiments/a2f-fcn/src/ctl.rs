//! Research control stream: netbench frames [type u8][len u32][body]; everything but bulk 'D' goes on a
//! second, higher-priority stream. FCN-S proper would have to classify frames in Gateway/Origin.
use anyhow::{ensure, Result};
use quinn::{RecvStream, SendStream};
use std::rc::Rc;
use tokio::io::{AsyncRead, AsyncReadExt, AsyncWriteExt};
use tokio::net::tcp::OwnedWriteHalf;
use tokio::sync::{mpsc, Mutex};

async fn frame<R: AsyncRead + Unpin>(r: &mut R) -> Result<Option<Vec<u8>>> {
    let mut h = [0u8; 5];
    if r.read_exact(&mut h).await.is_err() { return Ok(None) }
    let n = u32::from_be_bytes(h[1..].try_into()?) as usize;
    ensure!(n <= 1 << 20, "frame too long");
    let mut f = h.to_vec(); f.resize(5 + n, 0); r.read_exact(&mut f[5..]).await?;
    Ok(Some(f))
}
/// Server to client only.
pub async fn split(mut local: tokio::net::tcp::OwnedReadHalf, mut bulk: SendStream, mut ctl: SendStream) -> Result<()> {
    ctl.set_priority(1)?;
    let (tx, mut rx) = mpsc::channel::<Vec<u8>>(1024); // bulk waits here so control frames behind it can pass
    let reader = async move {
        while let Some(f) = frame(&mut local).await? {
            if f[0] == b'D' { tx.send(f).await?; } else { ctl.write_all(&f).await?; }
        }
        ctl.finish()?;
        anyhow::Ok(())
    };
    let writer = async move {
        while let Some(f) = rx.recv().await { bulk.write_all(&f).await?; }
        bulk.finish()?;
        anyhow::Ok(())
    };
    tokio::try_join!(reader, writer)?;
    Ok(())
}
pub async fn merge(bulk: RecvStream, ctl: RecvStream, local: OwnedWriteHalf) -> Result<()> {
    let w = Rc::new(Mutex::new(local));
    let pump = |mut r: RecvStream, w: Rc<Mutex<OwnedWriteHalf>>| async move {
        while let Some(f) = frame(&mut r).await? { w.lock().await.write_all(&f).await?; }
        anyhow::Ok(())
    };
    tokio::try_join!(pump(bulk, w.clone()), pump(ctl, w.clone()))?;
    w.lock().await.shutdown().await?;
    Ok(())
}
