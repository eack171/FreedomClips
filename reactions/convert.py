#!/usr/bin/env python3
"""Turns YAMNet's published weights (yamnet.pth) into weights.bin: half floats, batch norm folded in."""
import pickle, sys, io
import numpy as np
f = open(sys.argv[1], 'rb')
for _ in range(3): pickle.load(f)                      # magic number, protocol, system info
stores = {}
class U(pickle.Unpickler):
    def persistent_load(self, p):
        _, _, key, _, n = p[:5]; stores.setdefault(key, [n, None]); return key
    def find_class(self, m, n):
        if n == '_rebuild_tensor_v2': return lambda s, off, size, stride, *a: (s, off, size, stride)
        if n == 'OrderedDict':
            import collections; return collections.OrderedDict
        if n.endswith('Storage'): return n
        raise pickle.UnpicklingError(n)
sd = U(f).load(); keys = pickle.load(f)
for k in keys:
    n = int(np.frombuffer(f.read(8), '<i8')[0]); per = 4
    here = f.tell(); left = f.seek(0, 2) - here; f.seek(here)
    if n == 1: per = 8                                   # num_batches_tracked
    stores[k][1] = f.read(n * per)
def t(name):
    s, off, size, _ = sd[name]; c = int(np.prod(size)); return np.frombuffer(stores[s][1], '<f4')[off:off + c].reshape(size)
out = io.BytesIO(); w = lambda a: out.write(np.ascontiguousarray(a).astype('<f2').tobytes())
def unit(p, kind):
    k = t(p + '.conv.weight'); g = t(p + '.bn.weight') / np.sqrt(t(p + '.bn.running_var') + 1e-4); b = t(p + '.bn.bias') - t(p + '.bn.running_mean') * g
    k = k * g[:, None, None, None]
    w({'conv': lambda: k[:, 0].transpose(1, 2, 0), 'depth': lambda: k[:, 0].transpose(1, 2, 0), 'point': lambda: k[:, :, 0, 0].T}[kind]()); w(b)
unit('layer1.fused', 'conv')
for i in range(2, 15): unit(f'layer{i}.depthwise_conv', 'depth'); unit(f'layer{i}.pointwise_conv', 'point')
w(t('classifier.weight').T); w(t('classifier.bias'))
open(sys.argv[2], 'wb').write(out.getvalue()); print(len(out.getvalue()), 'bytes')
