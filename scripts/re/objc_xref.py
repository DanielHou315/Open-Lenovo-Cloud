"""Map ObjC methods in an x86_64 Mach-O to the string literals and selectors they reference.

usage: python3 -I scripts/re/objc_xref.py <binary> <otool -tV disassembly> > out.txt
"""
import re
import struct
import sys
from bisect import bisect_right

BIN, DIS = sys.argv[1], sys.argv[2]
data = open(BIN, "rb").read()

magic, cputype, _, _, ncmds, _, _, _ = struct.unpack_from("<IiiIIIII", data, 0)
assert magic == 0xFEEDFACF, "expected thin 64-bit Mach-O"
off = 32
sections = {}
segs = []
for _ in range(ncmds):
    cmd, size = struct.unpack_from("<II", data, off)
    if cmd == 0x19:  # LC_SEGMENT_64
        segname = data[off + 8:off + 24].rstrip(b"\0").decode()
        vmaddr, vmsize, fileoff, filesize = struct.unpack_from("<QQQQ", data, off + 24)
        segs.append((vmaddr, vmsize, fileoff))
        nsects = struct.unpack_from("<I", data, off + 64)[0]
        s = off + 72
        for _ in range(nsects):
            sect = data[s:s + 16].rstrip(b"\0").decode()
            addr, sz, foff = struct.unpack_from("<QQI", data, s + 32)
            sections[(segname, sect)] = (addr, sz, foff)
            s += 80
    off += size

BASE = 0x100000000


def v2o(va):
    for vmaddr, vmsize, fileoff in segs:
        if vmaddr <= va < vmaddr + vmsize:
            return va - vmaddr + fileoff
    return None


def ptr(va):
    """Read a pointer, decoding chained-fixup rebases heuristically."""
    o = v2o(va)
    if o is None or o + 8 > len(data):
        return 0
    raw = struct.unpack_from("<Q", data, o)[0]
    if raw >> 63:  # bind (import) — not a local target
        return 0
    t = raw & 0xFFFFFFFFF
    return t if t >= BASE else t + BASE


def cstr(va):
    o = v2o(va)
    if o is None:
        return None
    end = data.find(b"\0", o)
    return data[o:end].decode("utf-8", "replace")


def sect(seg, name):
    return sections.get((seg, name)) or sections.get(("__DATA_CONST", name)) or sections.get(("__DATA", name))


# CFStrings: 32-byte entries {isa, flags, cstr ptr, len}
cfs = {}
a, sz, _ = sect("__DATA", "__cfstring")
for va in range(a, a + sz, 32):
    p = ptr(va + 16)
    flags = struct.unpack_from("<Q", data, v2o(va + 8))[0]
    n = struct.unpack_from("<Q", data, v2o(va + 24))[0]
    if flags & 0xFFF != 0x7d0:  # 0x7c8 = 8-bit, 0x7d0 = UTF-16
        s = cstr(p)
    else:
        o = v2o(p)
        s = data[o:o + 2 * n].decode("utf-16-le", "replace") if o else None
    cfs[va] = s

# selector refs
selrefs = {}
a, sz, _ = sect("__DATA", "__objc_selrefs")
for va in range(a, a + sz, 8):
    selrefs[va] = cstr(ptr(va))

# classes -> methods
imps = {}
a, sz, _ = sect("__DATA", "__objc_classlist")


def methods_of(ro, cname, prefix):
    if not ro:
        return
    ml = ptr(ro + 32)
    if not ml:
        return
    entsize_flags, count = struct.unpack_from("<II", data, v2o(ml))
    entsize = entsize_flags & 0xFFFC
    relative = entsize_flags & 0x80000000
    for i in range(count):
        e = ml + 8 + i * entsize
        if relative:
            n_off, t_off, i_off = struct.unpack_from("<iii", data, v2o(e))
            name = cstr(ptr(e + n_off))
            imp = e + 8 + i_off
        else:
            name = cstr(ptr(e))
            imp = ptr(e + 16)
        if imp:
            imps[imp] = f"{prefix}[{cname} {name}]"


for va in range(a, a + sz, 8):
    cls = ptr(va)
    for c, prefix in ((cls, "-"), (ptr(cls) if cls else 0, "+")):
        if not c:
            continue
        ro = ptr(c + 32) & ~7
        cname = cstr(ptr(ro + 24)) if ro else "?"
        try:
            methods_of(ro, cname, prefix)
        except (struct.error, TypeError):
            pass  # Swift or malformed class data

starts = sorted(imps)
rip = re.compile(r"^([0-9a-f]+)\s+(\w+)\s+(-?0x[0-9a-f]+)\(%rip\)")
cur, seen = None, []


def flush():
    if cur and seen:
        print(imps[cur])
        for item in seen:
            print("   ", item)


with open(DIS) as f:
    for line in f:
        m = rip.match(line)
        if not m:
            continue
        addr = int(m.group(1), 16)
        i = bisect_right(starts, addr) - 1
        fn = starts[i] if i >= 0 else None
        if fn != cur:
            flush()
            cur, seen = fn, []
        disp = int(m.group(3), 16)
        target = addr + 7 + disp  # lea/mov rip-relative with disp32 are 7 bytes
        if target in cfs and cfs[target] is not None:
            seen.append(f'"{cfs[target]}"')
        elif target in selrefs:
            seen.append(f"@{selrefs[target]}")
flush()
print(f"# {len(cfs)} cfstrings, {len(selrefs)} selrefs, {len(imps)} methods", file=sys.stderr)
