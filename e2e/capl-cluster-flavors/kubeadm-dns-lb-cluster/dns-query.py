"""Resolve a name with an A query over DNS-over-TCP and print one IPv4 address per line."""
import socket
import struct
import sys

host, port, name = sys.argv[1], int(sys.argv[2]), sys.argv[3].rstrip(".")
question = b"".join(bytes([len(label)]) + label.encode() for label in name.split(".")) + b"\0"
query = struct.pack(">HHHHHH", 0x4341, 0x0100, 1, 0, 0, 0) + question + struct.pack(">HH", 1, 1)
with socket.create_connection((host, port), timeout=5) as conn:
    conn.sendall(struct.pack(">H", len(query)) + query)
    data = b""
    while len(data) < 2 or len(data) < 2 + struct.unpack(">H", data[:2])[0]:
        chunk = conn.recv(4096)
        if not chunk:
            break
        data += chunk
msg = data[2:]
if len(msg) < 12:
    sys.exit("short DNS reply (%d bytes)" % len(msg))
_, flags, qdcount, ancount, _, _ = struct.unpack(">HHHHHH", msg[:12])
if flags & 0xF:
    sys.exit("rcode %d" % (flags & 0xF))


def skip_name(offset):
    while True:
        length = msg[offset]
        if length & 0xC0 == 0xC0:
            return offset + 2
        if length == 0:
            return offset + 1
        offset += 1 + length


offset = 12
for _ in range(qdcount):
    offset = skip_name(offset) + 4
for _ in range(ancount):
    offset = skip_name(offset)
    rtype, _, _, rdlength = struct.unpack(">HHIH", msg[offset:offset + 10])
    offset += 10
    if rtype == 1 and rdlength == 4:
        print(socket.inet_ntoa(msg[offset:offset + 4]))
    offset += rdlength
