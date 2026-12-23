#!/usr/bin/env python3
"""Send IPv4 UDP datagrams through a live Firecracker slot."""

import argparse
import ctypes
import fcntl
import os
import socket
import struct
from functools import partial

ETH_P_ALL = 3
TUNGETIFF = 0x800454D2
TUNGETVNETHDRSZ = 0x800454D7
SYS_PIDFD_OPEN = 434
SYS_PIDFD_GETFD = 438
GUEST_MAC = bytes.fromhex("aafc00000001")


def internet_checksum(data):
    if len(data) % 2:
        data += b"\0"
    total = sum(struct.unpack(f"!{len(data) // 2}H", data))
    # Fold the carry into the 16-bit Internet checksum.
    total = (total & 0xFFFF) + (total >> 16)
    total += total >> 16
    return (~total) & 0xFFFF


def udp_frame(
    destination_mac,
    source_mac,
    source_ip,
    source_port,
    destination_ip,
    destination_port,
    packet_id,
    payload,
):
    body = payload.encode()
    # A zero UDP checksum is valid for IPv4.
    udp = struct.pack("!HHHH", source_port, destination_port, 8 + len(body), 0) + body
    header = struct.pack(
        "!BBHHHBBH4s4s",
        0x45,
        0,
        20 + len(udp),
        packet_id,
        0,
        64,
        socket.IPPROTO_UDP,
        0,
        socket.inet_aton(source_ip),
        socket.inet_aton(destination_ip),
    )
    header = header[:10] + struct.pack("!H", internet_checksum(header)) + header[12:]
    return destination_mac + source_mac + struct.pack("!H", 0x0800) + header + udp


def duplicate_tap(process_id, interface_name):
    libc = ctypes.CDLL(None, use_errno=True)
    pidfd = libc.syscall(SYS_PIDFD_OPEN, process_id, 0)
    if pidfd < 0:
        raise OSError(ctypes.get_errno(), "pidfd_open failed")
    try:
        for descriptor_name in os.listdir(f"/proc/{process_id}/fd"):
            descriptor_path = f"/proc/{process_id}/fd/{descriptor_name}"
            try:
                if os.readlink(descriptor_path) != "/dev/net/tun":
                    continue
            except FileNotFoundError:
                continue
            descriptor = libc.syscall(SYS_PIDFD_GETFD, pidfd, int(descriptor_name), 0)
            if descriptor < 0:
                raise OSError(ctypes.get_errno(), "pidfd_getfd failed for the slot TAP")
            request = struct.pack("16sH", interface_name.encode(), 0)
            try:
                response = fcntl.ioctl(descriptor, TUNGETIFF, request)
            except OSError:
                os.close(descriptor)
                raise
            actual_name = response[:16].split(b"\0", 1)[0].decode()
            if actual_name == interface_name:
                return descriptor
            os.close(descriptor)
    finally:
        os.close(pidfd)
    raise RuntimeError(f"no {interface_name} descriptor in Firecracker process {process_id}")


def send_from_guest(
    process_id,
    interface_name,
    destination_mac,
    destination_ip,
    destination_port,
    source_ip,
    source_port,
    packet_id,
    payload,
):
    descriptor = duplicate_tap(process_id, interface_name)
    try:
        response = fcntl.ioctl(descriptor, TUNGETVNETHDRSZ, struct.pack("i", 0))
        virtio_header_size = struct.unpack("i", response)[0]
        frame = udp_frame(
            destination_mac,
            GUEST_MAC,
            source_ip,
            source_port,
            destination_ip,
            destination_port,
            packet_id,
            payload,
        )
        packet = b"\0" * virtio_header_size + frame
        if os.write(descriptor, packet) != len(packet):
            raise OSError("short write to the slot TAP")
    finally:
        os.close(descriptor)


def send_from_host_veth(
    interface_name,
    destination_mac,
    source_ip,
    source_port,
    destination_ip,
    destination_port,
    packet_id,
    payload,
):
    with open(f"/sys/class/net/{interface_name}/address", encoding="ascii") as address_file:
        source_mac = bytes.fromhex(address_file.read().strip().replace(":", ""))
    frame = udp_frame(
        destination_mac,
        source_mac,
        source_ip,
        source_port,
        destination_ip,
        destination_port,
        packet_id,
        payload,
    )
    with socket.socket(socket.AF_PACKET, socket.SOCK_RAW, socket.htons(ETH_P_ALL)) as sender:
        sender.bind((interface_name, 0))
        if sender.send(frame) != len(frame):
            raise OSError("short send on the slot host veth")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--pid", type=int, required=True)
    parser.add_argument("--tap", default="fc-tap-0")
    parser.add_argument("--tap-mac", required=True)
    parser.add_argument("--host-veth", required=True)
    parser.add_argument("--uplink-mac", required=True)
    parser.add_argument("--guest-ip", required=True)
    parser.add_argument("--other-ip", required=True)
    parser.add_argument("--listener-ip", required=True)
    parser.add_argument("--listener-port", type=int, required=True)
    parser.add_argument("--token", required=True)
    arguments = parser.parse_args()
    tap_mac = bytes.fromhex(arguments.tap_mac.replace(":", ""))
    uplink_mac = bytes.fromhex(arguments.uplink_mac.replace(":", ""))

    from_guest = partial(
        send_from_guest,
        arguments.pid,
        arguments.tap,
        tap_mac,
        arguments.listener_ip,
        arguments.listener_port,
    )
    # Distinct source ports keep the direct-source check separate from the
    # conntrack entry created by the next two datagrams.
    from_guest(arguments.other_ip, 41000, 1, f"other-{arguments.token}")
    send_from_host_veth(
        arguments.host_veth,
        uplink_mac,
        arguments.listener_ip,
        arguments.listener_port,
        arguments.other_ip,
        41001,
        2,
        f"setup-{arguments.token}",
    )
    from_guest(arguments.other_ip, 41001, 3, f"reply-{arguments.token}")
    # The allowed datagram is last, so its arrival is also a barrier after the
    # three datagrams that must not reach the listener.
    from_guest(arguments.guest_ip, 41002, 4, f"own-{arguments.token}")


if __name__ == "__main__":
    main()
