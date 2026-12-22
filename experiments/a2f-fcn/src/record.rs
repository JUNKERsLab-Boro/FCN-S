//! A2F-FCN Experimental record layer: per message a wrapped single-use key record and a data record.
//! Derived from the message design of kcjsa/a2f (Apache-2.0). Not a reviewed cryptographic product.
use aes_gcm::{aead::{Aead, KeyInit, Payload}, Aes256Gcm, Nonce};
use anyhow::{bail, ensure, Result};
use chacha20poly1305::ChaCha20Poly1305;
use rand::{Rng, RngCore};

pub const MAX_PLAIN: usize = 16 * 1024;
pub const HDR: usize = 9; // type u8, message id u64
pub const MAX_BODY: usize = HDR + MAX_PLAIN + 16;
const KEY: u8 = 1;
const DATA: u8 = 2;

fn nonce(id: u64) -> [u8; 12] { let mut n = [0; 12]; n[4..].copy_from_slice(&id.to_be_bytes()); n }
fn hdr(t: u8, id: u64) -> [u8; HDR] { let mut h = [t; HDR]; h[1..].copy_from_slice(&id.to_be_bytes()); h }
fn frame(h: &[u8], body: &[u8], out: &mut Vec<u8>) {
    out.extend_from_slice(&((h.len() + body.len()) as u32).to_be_bytes()); out.extend_from_slice(h); out.extend_from_slice(body);
}

/// One direction of a session. Wrap keys come from the handshake; message ids are a strict counter.
pub struct Half { aes: Aes256Gcm, cha: ChaCha20Poly1305, next: u64, key: Option<[u8; 32]>, data: Option<Vec<u8>> }

impl Half {
    pub fn new(k: &[u8; 32]) -> Self {
        // Two independent wrap keys from the one direction key, by AEAD of fixed blocks.
        let prf = Aes256Gcm::new(k.into());
        let sub = |label: u64| { let c = prf.encrypt(Nonce::from_slice(&nonce(label)), &[0u8; 32][..]).unwrap(); <[u8; 32]>::try_from(&c[..32]).unwrap() };
        Half { aes: Aes256Gcm::new(&sub(u64::MAX).into()), cha: ChaCha20Poly1305::new(&sub(u64::MAX - 1).into()), next: 0, key: None, data: None }
    }
    pub fn seal(&mut self, plain: &[u8], out: &mut Vec<u8>) {
        assert!(plain.len() <= MAX_PLAIN);
        let (id, mut k) = (self.next, [0u8; 32]); self.next += 1;
        rand::thread_rng().fill_bytes(&mut k);
        let (n, hk, hd) = (nonce(id), hdr(KEY, id), hdr(DATA, id));
        let inner = self.aes.encrypt(Nonce::from_slice(&n), Payload { msg: &k, aad: &hk }).unwrap();
        let wrapped = self.cha.encrypt(Nonce::from_slice(&n), Payload { msg: &inner, aad: &hk }).unwrap();
        let data = Aes256Gcm::new(&k.into()).encrypt(Nonce::from_slice(&n), Payload { msg: plain, aad: &hd }).unwrap();
        if rand::thread_rng().gen() { frame(&hk, &wrapped, out); frame(&hd, &data, out) } else { frame(&hd, &data, out); frame(&hk, &wrapped, out) }
    }
    /// Takes one record (without the length prefix). Holds at most one half of one message. Any error is fatal to the session.
    pub fn open(&mut self, rec: &[u8]) -> Result<Option<Vec<u8>>> {
        ensure!(rec.len() > HDR && rec.len() <= MAX_BODY, "bad record length");
        let (h, body) = rec.split_at(HDR);
        let (t, id) = (h[0], u64::from_be_bytes(h[1..].try_into().unwrap()));
        ensure!(id == self.next, "replayed or out-of-order message");
        let n = nonce(id);
        match t {
            KEY if self.key.is_none() => {
                let inner = self.cha.decrypt(Nonce::from_slice(&n), Payload { msg: body, aad: h }).map_err(|_| anyhow::anyhow!("bad key record"))?;
                let k = self.aes.decrypt(Nonce::from_slice(&n), Payload { msg: &inner, aad: h }).map_err(|_| anyhow::anyhow!("bad key record"))?;
                self.key = Some(k.try_into().map_err(|_| anyhow::anyhow!("bad key size"))?);
            }
            DATA if self.data.is_none() => self.data = Some(body.to_vec()),
            _ => bail!("unexpected record"),
        }
        let (Some(k), Some(_)) = (&self.key, &self.data) else { return Ok(None) };
        let d = self.data.take().unwrap();
        let plain = Aes256Gcm::new(k.into()).decrypt(Nonce::from_slice(&n), Payload { msg: &d, aad: &hdr(DATA, id) }).map_err(|_| anyhow::anyhow!("bad data record"))?;
        self.key = None;
        self.next += 1;
        Ok(Some(plain))
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    fn records(mut b: &[u8]) -> Vec<Vec<u8>> {
        let mut v = vec![];
        while !b.is_empty() { let n = u32::from_be_bytes(b[..4].try_into().unwrap()) as usize; v.push(b[4..4 + n].to_vec()); b = &b[4 + n..]; }
        v
    }
    fn sealed(p: &[u8]) -> Vec<Vec<u8>> { let mut o = vec![]; Half::new(&[1; 32]).seal(p, &mut o); records(&o) }
    #[test]
    fn roundtrip_and_replay() {
        for _ in 0..32 {
            let r = sealed(b"hi"); let mut rx = Half::new(&[1; 32]);
            assert!(rx.open(&r[0]).unwrap().is_none());
            assert_eq!(rx.open(&r[1]).unwrap().unwrap(), b"hi");
            assert!(rx.open(&r[0]).is_err());
        }
    }
    #[test]
    fn every_flipped_byte_is_rejected() {
        let r = sealed(b"payload");
        for i in 0..2 {
            for j in 0..r[i].len() {
                let mut bad = r.clone(); bad[i][j] ^= 1;
                let mut rx = Half::new(&[1; 32]);
                assert!(rx.open(&bad[0]).and_then(|_| rx.open(&bad[1])).is_err(), "record {i} byte {j}");
            }
        }
    }
    #[test]
    fn bounds_and_wrong_key() {
        assert!(Half::new(&[1; 32]).open(&[0; MAX_BODY + 1]).is_err());
        let r = sealed(b"x"); let mut rx = Half::new(&[2; 32]);
        assert!(rx.open(&r[0]).and_then(|_| rx.open(&r[1])).is_err());
    }
}
