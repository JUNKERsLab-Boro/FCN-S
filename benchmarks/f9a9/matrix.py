#!/usr/bin/env python3
"""The full comparison: every variant, condition and number of players, in random order, rep by rep.

Interrupted runs continue where they stopped (bench.py skips what the output file has)."""
import ctypes,signal,subprocess,sys
ctypes.CDLL(None).prctl(36,1,0,0,0); signal.signal(signal.SIGCHLD,signal.SIG_DFL) # adopt what bench leaves behind
out,reps=sys.argv[1],int(sys.argv[2])
import os
for rep in range(reps):
    for conds,secs in(('normal,slow,latency,loss1,loss5',14),('outage,bwdrop',25)):
        subprocess.run([sys.executable,os.path.dirname(os.path.abspath(__file__))+'/bench.py','-o',out,'--conds',conds,'--secs',str(secs),
            '--players','1,2,4,8,16,32','--variants','raw,rc1,ng-tcp,quic,quic-ctl,mux,mux-ctl','--reps','1','--rep0',str(rep)])
        try:
            while os.waitpid(-1,os.WNOHANG)[0]: pass
        except ChildProcessError: pass
print('matrix done',flush=True)
