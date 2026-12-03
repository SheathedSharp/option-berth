"""Redis RESP2 protocol over a plain TCP socket.

Covers the five reply types RESP2 defines (`+` simple string, `-` error, `:`
integer, `$` bulk string, `*` array), including the null bulk string (`$-1`)
and the null array (`*-1`). Commands are sent as arrays of bulk strings
exactly as `redis-cli` sends them.
"""
from __future__ import annotations

import socket
from typing import Any


class RedisError(Exception):
    """An `-ERR ...` reply from the server."""


class RedisReplyError(RedisError):
    """A reply whose shape this client did not expect for that command."""


def _encode(args: tuple[Any, ...]) -> bytes:
    parts = [b"*" + str(len(args)).encode() + b"\r\n"]
    for arg in args:
        data = arg if isinstance(arg, bytes) else str(arg).encode("utf-8")
        parts.append(b"$" + str(len(data)).encode() + b"\r\n" + data + b"\r\n")
    return b"".join(parts)


class RedisClient:
    """One connection; every command reads exactly one reply."""

    def __init__(
        self, host: str = "127.0.0.1", port: int = 6379, timeout: float = 5.0
    ) -> None:
        self.host = host
        self.port = int(port)
        self.timeout = float(timeout)
        self._sock: socket.socket | None = None
        self._reader: Any = None

    def connect(self) -> "RedisClient":
        if self._sock is not None:
            return self
        sock = socket.create_connection((self.host, self.port), timeout=self.timeout)
        sock.settimeout(self.timeout)
        self._sock = sock
        self._reader = sock.makefile("rb")
        return self

    def close(self) -> None:
        reader, self._reader = self._reader, None
        sock, self._sock = self._sock, None
        if reader is not None:
            try:
                reader.close()
            except OSError:
                pass
        if sock is not None:
            try:
                sock.close()
            except OSError:
                pass

    def __enter__(self) -> "RedisClient":
        return self.connect()

    def __exit__(self, *_: object) -> None:
        self.close()

    # -- protocol ----------------------------------------------------------

    def _read_line(self) -> bytes:
        assert self._reader is not None
        line = self._reader.readline()
        if not line:
            raise ConnectionError("redis closed the connection")
        if not line.endswith(b"\r\n"):
            raise ConnectionError("redis sent a truncated line")
        return line[:-2]

    def _read_reply(self) -> Any:
        line = self._read_line()
        prefix, rest = line[:1], line[1:]
        if prefix == b"+":
            return rest.decode("utf-8", "replace")
        if prefix == b"-":
            raise RedisError(rest.decode("utf-8", "replace"))
        if prefix == b":":
            return int(rest)
        if prefix == b"$":
            size = int(rest)
            if size == -1:
                return None
            assert self._reader is not None
            data = self._reader.read(size)
            if len(data) != size or self._reader.read(2) != b"\r\n":
                raise ConnectionError("redis sent a truncated bulk string")
            return data.decode("utf-8", "replace")
        if prefix == b"*":
            size = int(rest)
            if size == -1:
                return None
            return [self._read_reply() for _ in range(size)]
        raise RedisReplyError(f"unknown reply prefix {prefix!r}")

    # -- public API --------------------------------------------------------

    def cmd(self, *args: Any) -> Any:
        """Send one command and return its decoded reply."""
        if self._sock is None:
            self.connect()
        assert self._sock is not None
        self._sock.sendall(_encode(args))
        return self._read_reply()

    def ping(self) -> bool:
        try:
            return self.cmd("PING") == "PONG"
        except (RedisError, OSError, ConnectionError):
            return False

    def get(self, key: str) -> str | None:
        reply = self.cmd("GET", key)
        return reply if reply is None or isinstance(reply, str) else str(reply)

    def set(self, key: str, value: str, ex: int | None = None) -> bool:
        args: list[Any] = ["SET", key, value]
        if ex is not None:
            args.extend(["EX", int(ex)])
        return self.cmd(*args) == "OK"

    def delete(self, key: str) -> int:
        return int(self.cmd("DEL", key) or 0)
