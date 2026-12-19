import gc
import zlib

COLLECT_EVERY_ZLIB_STREAMS = 500

zlib_streams_made = [0]


def collecting_every_few_streams(make_stream):
    def make(*args, **kwargs):
        zlib_streams_made[0] += 1
        if zlib_streams_made[0] % COLLECT_EVERY_ZLIB_STREAMS == 0:
            gc.collect()
        return make_stream(*args, **kwargs)

    return make


zlib.compressobj = collecting_every_few_streams(zlib.compressobj)
zlib.decompressobj = collecting_every_few_streams(zlib.decompressobj)
