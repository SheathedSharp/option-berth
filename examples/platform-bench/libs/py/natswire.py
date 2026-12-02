"""NATS text protocol over a plain TCP socket.

The server opens with `INFO {...}\\r\\n`; the client answers with `CONNECT
{...}\\r\\n` and then uses `PUB`, `SUB`, `PING` and reads `MSG`. This client
speaks the part the benchmark uses: fire-and-forget publish, one subscription,
and a receive call with a deadline. A `PING` from the server is answered with
`PONG` inside `next_message`, which is also the liveness signal the workers
forward to their heartbeat.
"""
from __future__ import annotations

import json
import socket
import time


class NatsError(Exception):
    """The server answered `-ERR ...`."""


class NatsClient:
    def __init__(
        self, host: str = "127.0.0.1", port: int = 4222, timeout: float = 5.0
    ) -> None:
        self.host = host
        self.port = int(port)
        self.timeout = float(timeout)
        self._sock: socket.socket | None = None
        self._buf = bytearray()

    # -- lifecycle ---------------------------------------------------------

    def connect(self) -> "NatsClient":
        if self._sock is not None:
            return self
        sock = socket.create_connection((self.host, self.port), timeout=self.timeout)
        sock.settimeout(self.timeout)
        self._sock = sock
        self._buf.clear()
        self._sock.settimeout(self.timeout)
        line = self._read_line()
        if line is None or not line.startswith(b"INFO "):
            self.close()
            raise NatsError(f"expected INFO from the server, got {line!r}")
        self._send(
            b'CONNECT {"verbose":false,"pedantic":false,"lang":"py","version":"bench"}\r\n'
        )
        return self

    def close(self) -> None:
        sock, self._sock = self._sock, None
        self._buf.clear()
        if sock is not None:
            try:
                sock.close()
            except OSError:
                pass

    def __enter__(self) -> "NatsClient":
        return self.connect()

    def __exit__(self, *_: object) -> None:
        self.close()

    # -- transport ---------------------------------------------------------

    def _send(self, data: bytes) -> None:
        if self._sock is None:
            self.connect()
        assert self._sock is not None
        self._sock.sendall(data)

    def _read_line(self) -> bytes | None:
        """One CRLF-terminated line, or None on timeout.

        Bytes that arrived without their terminator stay buffered, so a caller
        that times out and returns can resume on the next call.
        """
        assert self._sock is not None
        while True:
            index = self._buf.find(b"\r\n")
            if index >= 0:
                line = bytes(self._buf[:index])
                del self._buf[: index + 2]
                return line
            try:
                chunk = self._sock.recv(4096)
            except socket.timeout:
                return None
            if not chunk:
                raise ConnectionError("nats closed the connection")
            self._buf.extend(chunk)

    def _read_exact(self, size: int) -> bytes:
        assert self._sock is not None
        while len(self._buf) < size:
            chunk = self._sock.recv(4096)
            if not chunk:
                raise ConnectionError("nats closed the connection")
            self._buf.extend(chunk)
        data = bytes(self._buf[:size])
        del self._buf[:size]
        return data

    def _discard_crlf(self) -> None:
        if self._read_exact(2) != b"\r\n":
            raise ConnectionError("nats sent a malformed payload terminator")

    # -- public API --------------------------------------------------------

    def ping(self) -> bool:
        try:
            self._send(b"PING\r\n")
            deadline = time.monotonic() + self.timeout
            while True:
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    return False
                assert self._sock is not None
                self._sock.settimeout(remaining)
                line = self._read_line()
                if line is None:
                    return False
                if line == b"PING":
                    self._send(b"PONG\r\n")
                    continue
                if line == b"PONG":
                    return True
                if line.startswith(b"-ERR"):
                    return False
                # INFO or a stray PONG/+OK: keep reading for our PONG.
        except (OSError, ConnectionError, NatsError):
            return False

    def publish(self, subject: str, payload: bytes) -> None:
        if isinstance(payload, str):
            payload = payload.encode("utf-8")
        self._send(
            b"PUB " + subject.encode() + b" " + str(len(payload)).encode() + b"\r\n"
        )
        self._send(payload + b"\r\n")

    def subscribe(self, subject: str, sid: str = "1") -> None:
        self._send(b"SUB " + subject.encode() + b" " + str(sid).encode() + b"\r\n")

    def next_message(self, timeout: float = 1.0) -> tuple[str, bytes] | None:
        """One `(subject, payload)`, or None when the deadline passes."""
        deadline = time.monotonic() + float(timeout)
        assert self._sock is not None
        while True:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                return None
            self._sock.settimeout(remaining)
            try:
                line = self._read_line()
            except socket.timeout:
                return None
            if line is None:
                return None
            if line == b"PING":
                self._send(b"PONG\r\n")
                continue
            if line in (b"PONG", b"+OK") or line.startswith(b"INFO "):
                continue
            if line.startswith(b"-ERR"):
                raise NatsError(line.decode("utf-8", "replace"))
            if not line.startswith(b"MSG "):
                continue
            parts = line.split()
            if len(parts) < 4:
                raise NatsError(f"malformed MSG line: {line!r}")
            subject = parts[1].decode("utf-8", "replace")
            size = int(parts[-1])
            remaining = deadline - time.monotonic()
            self._sock.settimeout(max(remaining, 0.01))
            payload = self._read_exact(size)
            self._discard_crlf()
            return subject, payload

    @staticmethod
    def encode_message(record: dict[str, object]) -> bytes:
        return json.dumps(record, separators=(",", ":")).encode("utf-8")
