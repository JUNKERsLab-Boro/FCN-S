//! Adapter for unmodified kcjsa/a2f over a stream, for measurement only.
use a2f::{A2FConfig, A2FReceiver, A2FSender, Packet};
use anyhow::{anyhow, Result};

pub struct Tx { s: A2FSender, id: u64 }
pub struct Rx(A2FReceiver);

pub fn pair(psk: [u8; 32]) -> (Tx, Rx) {
    let c = A2FConfig::default();
    (Tx { s: A2FSender::new(psk, &c), id: 0 }, Rx(A2FReceiver::new(psk, &c)))
}
impl Tx {
    pub fn seal(&mut self, plain: &[u8], out: &mut Vec<u8>) -> Result<()> {
        self.id += 1;
        let k = self.s.generate_key_packet(self.id).map_err(|e| anyhow!("{e}"))?;
        let d = self.s.encrypt_data(plain, self.id).map_err(|e| anyhow!("{e}"))?;
        for p in self.s.shuffle_packets(vec![k, d]) {
            let b = p.serialize().map_err(|e| anyhow!("{e}"))?;
            out.extend_from_slice(&(b.len() as u32).to_be_bytes()); out.extend_from_slice(&b);
        }
        Ok(())
    }
}
impl Rx {
    pub fn open(&mut self, rec: &[u8]) -> Result<Option<Vec<u8>>> {
        self.0.receive_packet(Packet::deserialize(rec).map_err(|e| anyhow!("{e}"))?).map_err(|e| anyhow!("{e}"))
    }
}
