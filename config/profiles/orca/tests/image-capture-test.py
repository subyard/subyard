"""Exercise the actual kernel BPF program on unprivileged datagram sockets."""

import importlib.util
import ipaddress
from pathlib import Path
import socket
import struct
import unittest

spec = importlib.util.spec_from_file_location("capture", Path(__file__).with_name("e2e") / "image-capture.py")
capture = importlib.util.module_from_spec(spec)
spec.loader.exec_module(capture)


def frame(src, dst, protocol, ports, options=0, fragment=0):
    src, dst = map(ipaddress.ip_address, (src, dst))
    if src.version == 4:
        ip = struct.pack("!BBHHHBBH", 0x45 + options, 0, 0, 0, fragment, 64, protocol, 0)
        ethernet = b"\x00" * 12 + b"\x08\x00"
    else:
        ip = struct.pack("!IHBB", 0x60000000, 0, protocol, 64)
        ethernet = b"\x00" * 12 + b"\x86\xdd"
    return ethernet + ip + src.packed + dst.packed + b"\x00" * (4 * options) + struct.pack("!HH", *ports)


class CaptureFilterTest(unittest.TestCase):
    def test_selects_dns_and_peers_only(self):
        for a, b, peer in (("192.0.2.1", "192.0.2.2", "203.0.113.5"),
                           ("2001:db8::1", "2001:db8::2", "2001:db8:0:1::5")):
            sender, receiver = socket.socketpair(type=socket.SOCK_DGRAM)
            with sender, receiver:
                receiver.setblocking(False)
                capture.attach_filter(receiver, capture.capture_filter({ipaddress.ip_address(peer)}))
                for src, dst, protocol, ports, expected in (
                    (a, b, 17, (40053, 53), True),
                    (b, a, 17, (53, 40053), True),
                    (a, b, 6, (40053, 53), True),
                    (a, b, 17, (40053, 443), False),
                    (a, b, 6, (40053, 443), False),
                    (a, b, 1, (53, 53), False),
                    (a, peer, 6, (40053, 443), True),
                    (peer, a, 17, (443, 40053), True),
                    (a, str(ipaddress.ip_address(peer) + 1), 6, (40053, 443), False),
                ):
                    with self.subTest(src=src, dst=dst, protocol=protocol, ports=ports):
                        packet = frame(src, dst, protocol, ports)
                        sender.send(packet)
                        if expected:
                            self.assertEqual(receiver.recv(65535), packet)
                        else:
                            with self.assertRaises(BlockingIOError):
                                receiver.recv(65535)

    def test_ipv4_options_and_fragments(self):
        sender, receiver = socket.socketpair(type=socket.SOCK_DGRAM)
        with sender, receiver:
            receiver.setblocking(False)
            capture.attach_filter(receiver, capture.capture_filter(set()))
            packet = frame("192.0.2.1", "192.0.2.2", 17, (12345, 53), options=2)
            sender.send(packet)
            self.assertEqual(receiver.recv(65535), packet)
            sender.send(frame("192.0.2.1", "192.0.2.2", 17, (12345, 53), fragment=1))
            with self.assertRaises(BlockingIOError):
                receiver.recv(65535)


if __name__ == "__main__":
    unittest.main()
