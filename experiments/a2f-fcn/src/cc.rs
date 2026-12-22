//! Research controller around quinn's: loss-adaptive switching, reset on persistent congestion,
//! and a temporary window bonus so a probe can leave right after an outage.
use quinn::congestion::{BbrConfig, Controller, ControllerFactory, CubicConfig, NewRenoConfig};
use quinn_proto::RttEstimator;
use std::{any::Any, sync::atomic::{AtomicU64, Ordering::Relaxed}, sync::Arc, time::{Duration, Instant}};

#[derive(Clone, Copy, PartialEq, Debug)]
pub enum Mode { Cubic, Bbr, NewReno, Adaptive, BbrReset }
// shortcut: one bonus per process, not per connection; make it per connection before any real use
pub static BONUS: AtomicU64 = AtomicU64::new(0);

fn build(bbr: bool, reno: bool, now: Instant, mtu: u16) -> Box<dyn Controller> {
    if bbr { Arc::new(BbrConfig::default()).build(now, mtu) } else if reno { Arc::new(NewRenoConfig::default()).build(now, mtu) } else { Arc::new(CubicConfig::default()).build(now, mtu) }
}
pub struct Factory(pub Mode);
impl ControllerFactory for Factory {
    fn build(self: Arc<Self>, now: Instant, mtu: u16) -> Box<dyn Controller> {
        let m = self.0;
        Box::new(Ctl { mode: m, bbr: matches!(m, Mode::Bbr | Mode::BbrReset), inner: build(matches!(m, Mode::Bbr | Mode::BbrReset), m == Mode::NewReno, now, mtu), mtu, srtt: Duration::ZERO, min: Duration::ZERO, score: 0 })
    }
}
struct Ctl { mode: Mode, bbr: bool, inner: Box<dyn Controller>, mtu: u16, srtt: Duration, min: Duration, score: i32 }

/// Adaptive rule: loss with no queue (srtt near min) is evidence for random loss, loss with a long queue for congestion.
fn step(score: i32, bbr: bool, srtt: Duration, min: Duration) -> (i32, bool) {
    let s = if srtt < min + min / 4 + Duration::from_millis(5) { (score + 1).min(3) } else if srtt > min * 2 { (score - 1).max(-3) } else { score };
    (s, if s >= 3 { true } else if s <= -3 { false } else { bbr })
}
impl Controller for Ctl {
    fn on_sent(&mut self, now: Instant, bytes: u64, pn: u64) { self.inner.on_sent(now, bytes, pn) }
    fn on_ack(&mut self, now: Instant, sent: Instant, bytes: u64, app_limited: bool, rtt: &RttEstimator) {
        BONUS.store(0, Relaxed);
        self.srtt = rtt.get(); self.min = rtt.min();
        self.inner.on_ack(now, sent, bytes, app_limited, rtt)
    }
    fn on_end_acks(&mut self, now: Instant, in_flight: u64, app_limited: bool, largest: Option<u64>) { self.inner.on_end_acks(now, in_flight, app_limited, largest) }
    fn on_congestion_event(&mut self, now: Instant, sent: Instant, persistent: bool, lost: u64) {
        if self.mode == Mode::Adaptive && lost > 0 {
            let (s, bbr) = step(self.score, self.bbr, self.srtt, self.min);
            self.score = s;
            if bbr != self.bbr { self.bbr = bbr; self.inner = build(bbr, false, now, self.mtu); }
        }
        if self.mode == Mode::BbrReset && persistent { self.inner = build(true, false, now, self.mtu); return }
        self.inner.on_congestion_event(now, sent, persistent, lost)
    }
    fn on_mtu_update(&mut self, mtu: u16) { self.mtu = mtu; self.inner.on_mtu_update(mtu) }
    fn window(&self) -> u64 { self.inner.window() + BONUS.load(Relaxed) }
    fn clone_box(&self) -> Box<dyn Controller> { Box::new(Ctl { inner: self.inner.clone_box(), ..*self }) }
    fn initial_window(&self) -> u64 { self.inner.initial_window() }
    fn into_any(self: Box<Self>) -> Box<dyn Any> { self }
}

/// Server or client: when packets arrive again after a silence, let one probe out so that its ACK
/// triggers loss detection now instead of at the next exponentially backed-off probe timeout.
pub async fn kick(c: quinn::Connection) {
    let (mut seen, mut last) = (0, Instant::now());
    while c.close_reason().is_none() {
        tokio::time::sleep(Duration::from_millis(100)).await;
        let n = c.stats().udp_rx.datagrams;
        if n == seen { continue }
        if last.elapsed() > Duration::from_secs(1) { BONUS.store(1 << 20, Relaxed); let _ = c.send_datagram(vec![0].into()); }
        (seen, last) = (n, Instant::now());
    }
}
/// Keep the send buffer near twice the congestion window so queued bytes follow bandwidth x RTT.
pub async fn dynamic_queue(c: quinn::Connection) {
    while c.close_reason().is_none() {
        c.set_send_window((2 * c.stats().path.cwnd).max(64 * 1024));
        tokio::time::sleep(Duration::from_millis(100)).await;
    }
}
#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn adaptive_needs_three_low_delay_losses() {
        let ms = Duration::from_millis;
        let (mut s, mut b) = (0, false);
        for _ in 0..2 { (s, b) = step(s, b, ms(30), ms(30)); }
        assert!(!b);
        (s, b) = step(s, b, ms(30), ms(30));
        assert!(b);
        for _ in 0..6 { (s, b) = step(s, b, ms(200), ms(30)); }
        assert!(!b);
    }
}
