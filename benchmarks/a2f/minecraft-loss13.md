Gate 0.83.4, Paper, FCN-S NextGen, one player, 13% loss + 15 ms each way on the Gateway-Origin link only; 3 runs, median [min-max] seconds. kaN shows Keep Alives received in 40 s.

| link | spawn s | 250th chunk s | Keep Alive max gap s |
|---|---|---|---|
| base | 2.89 [2.06-3.10] | 20.09 [17.73-20.65] | 6.36 [5.92-6.98] |
| tcp-a2f | 2.42 [2.39-6.31] | 22.01 [19.39-22.39] | 6.44 [5.03-6.98] |
| quic-none | 3.52 [2.14-3.84] | 8.74 [7.42-11.29] | 1.72 [1.68-2.58] |
| quic-a2f | 2.63 [2.24-3.59] | 8.18 [6.65-11.07] | 2.42 [1.56-2.87] |
| kcp-a2f | 2.04 [2.03-2.12] | 5.92 [5.85-5.95] | 1.22 [1.08-1.23] |
