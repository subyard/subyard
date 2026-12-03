"""Capture DNS and Incus image peer traffic in a disposable Orca lease."""

import ctypes
import ipaddress
import signal
import socket
import struct
import sys


def capture_filter(peers):
    """Build a classic BPF filter for untagged Ethernet IPv4 and IPv6."""
    accept = (0x06, 0, 0, 131072)
    reject = (0x06, 0, 0, 0)

    def match_peers(version, offsets):
        instructions = []
        for offset in offsets:
            for peer in sorted(p for p in peers if p.version == version):
                words = struct.unpack(f"!{len(peer.packed) // 4}I", peer.packed)
                for index, word in enumerate(words):
                    instructions.append((0x20, 0, 0, offset + 4 * index))
                    instructions.append((0x15, 0, 2 * (len(words) - index) - 1, word))
                instructions.append(accept)
        return instructions

    def dns(protocol, load_ports):
        return [
            (0x30, 0, 0, protocol),
            (0x15, 1, 0, socket.IPPROTO_UDP),
            (0x15, 0, len(load_ports) + 1, socket.IPPROTO_TCP),
            *load_ports,
            accept,
            reject,
        ]

    ipv4 = match_peers(4, (26, 30)) + dns(23, [
        (0x28, 0, 0, 20), (0x45, 6, 0, 0x1FFF),  # Only the initial fragment has ports.
        (0xB1, 0, 0, 14),  # X = IP header length
        (0x48, 0, 0, 14), (0x15, 2, 0, 53),
        (0x48, 0, 0, 16), (0x15, 0, 1, 53),
    ])
    ipv6 = match_peers(6, (22, 38)) + dns(20, [
        (0x28, 0, 0, 54), (0x15, 2, 0, 53),
        (0x28, 0, 0, 56), (0x15, 0, 1, 53),
    ])
    # Use an unconditional jump so peer count is not limited by the 8-bit branch offsets.
    return [(0x28, 0, 0, 12), (0x15, 1, 0, 0x0800), (0x05, 0, 0, len(ipv4)),
            *ipv4, (0x15, 0, 1, 0x86DD), (0x05, 0, 0, 1), reject, *ipv6]


def attach_filter(sock, instructions):
    class Filter(ctypes.Structure):
        _fields_ = [("code", ctypes.c_ushort), ("jt", ctypes.c_ubyte),
                    ("jf", ctypes.c_ubyte), ("k", ctypes.c_uint)]

    class Program(ctypes.Structure):
        _fields_ = [("len", ctypes.c_ushort), ("filter", ctypes.POINTER(Filter))]

    filters = (Filter * len(instructions))(*(Filter(*i) for i in instructions))
    program = Program(len(instructions), filters)
    libc = ctypes.CDLL(None, use_errno=True)
    if libc.setsockopt(sock.fileno(), socket.SOL_SOCKET, 26, ctypes.byref(program),
                       ctypes.sizeof(program)):
        error = ctypes.get_errno()
        raise OSError(error, "SO_ATTACH_FILTER failed")


def dns_name(packet, start):
    position, labels = start + 12, []
    while position < len(packet) and 0 < packet[position] <= 63:
        length = packet[position]
        end = position + 1 + length
        if end >= len(packet):
            return None
        labels.append(packet[position + 1:end])
        position = end
    if position < len(packet) and packet[position] == 0 and labels:
        name = b".".join(labels).decode("ascii", "ignore")
        if all(c.isalnum() or c in ".-_" for c in name) and not name.endswith(".arpa"):
            return name
    return None


def capture(interface, image_peers):
    running = True

    def stop(*_):
        nonlocal running
        running = False

    signal.signal(signal.SIGTERM, stop)
    with socket.socket(socket.AF_PACKET, socket.SOCK_RAW, socket.htons(3)) as eth:
        eth.setsockopt(socket.SOL_SOCKET, socket.SO_RCVBUF, 8 * 1024 * 1024)
        attach_filter(eth, capture_filter(image_peers))
        eth.bind((interface, 0))
        eth.settimeout(0.5)
        image_bytes = {False: 0, True: 0}
        names = set()
        print("NETWORK_MONITOR ready", flush=True)
        while running:
            try:
                packet, link = eth.recvfrom(131072)
            except TimeoutError:
                continue
            outgoing = link[2] == socket.PACKET_OUTGOING
            if packet[12:14] == b"\x08\x00" and len(packet) >= 34:
                src, dst = packet[26:30], packet[30:34]
                protocol, transport = packet[23], 14 + (packet[14] & 15) * 4
                if int.from_bytes(packet[20:22], "big") & 0x1fff:
                    protocol = None
            elif packet[12:14] == b"\x86\xdd" and len(packet) >= 54:
                src, dst = packet[22:38], packet[38:54]
                protocol, transport = packet[20], 54
            else:
                continue
            if ipaddress.ip_address(dst if outgoing else src) in image_peers:
                image_bytes[outgoing] += len(packet)
            if outgoing and packet[transport + 2:transport + 4] == b"\x00\x35":
                if protocol == socket.IPPROTO_UDP:
                    name = dns_name(packet, transport + 8)
                elif protocol == socket.IPPROTO_TCP and len(packet) >= transport + 20:
                    name = dns_name(packet, transport + (packet[transport + 12] >> 4) * 4 + 2)
                else:
                    name = None
                if name:
                    names.add(name)
        packets, dropped = struct.unpack("II", eth.getsockopt(263, 6, 8))
        print(f"NETWORK_CAPTURE packets={packets} dropped={dropped}")
        print(f"NETWORK_IMAGE_PEERS rx_bytes={image_bytes[False]}")
        print(f"NETWORK_IMAGE_PEERS tx_bytes={image_bytes[True]}")
        for name in sorted(names):
            print("NETWORK_DNS", name)


if __name__ == "__main__":
    capture(sys.argv[1], {ipaddress.ip_address(addr) for addr in sys.argv[2:]})
