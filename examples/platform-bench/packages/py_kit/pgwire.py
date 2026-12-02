"""PostgreSQL v3.0 simple-query protocol over a plain TCP socket.

Only the subset this benchmark needs: startup, user/database parameters, one
query at a time, text results. No TLS, no extended protocol, no binary values.
The point is that the benchmark has no installable dependency: any language
runtime that can open a socket can talk to the container.

The wire format is described in the PostgreSQL documentation, "Frontend/Backend
Protocol", message formats `StartupMessage`, `Query`, `RowDescription`,
`DataRow`, `CommandComplete`, `ErrorResponse` and `Terminate`.
"""
from __future__ import annotations

import socket
import struct

PROTOCOL_VERSION = 196608  # 3.0

# Message type bytes this client understands.
_MSG_AUTHENTICATION = b"R"
_MSG_PARAMETER_STATUS = b"S"
_MSG_BACKEND_KEY_DATA = b"K"
_MSG_READY_FOR_QUERY = b"Z"
_MSG_ROW_DESCRIPTION = b"T"
_MSG_DATA_ROW = b"D"
_MSG_COMMAND_COMPLETE = b"C"
_MSG_EMPTY_QUERY = b"I"
_MSG_ERROR = b"E"
_MSG_NOTICE = b"N"


class PgError(Exception):
    """An ErrorResponse from the server, carrying its structured fields."""

    def __init__(self, fields: dict[str, str]) -> None:
        self.fields = fields
        self.severity = fields.get("S", "")
        self.code = fields.get("C", "")
        self.message = fields.get("M", "")
        detail = f"{self.severity or 'ERROR'} {self.code}: {self.message}"
        super().__init__(detail.strip())


def sql_quote(value: str) -> str:
    """Quote a string as a SQL literal the way the server expects."""
    return "'" + value.replace("'", "''") + "'"


def _parse_error(payload: bytes) -> dict[str, str]:
    fields: dict[str, str] = {}
    for part in payload.split(b"\x00"):
        if not part:
            continue
        fields[chr(part[0])] = part[1:].decode("utf-8", "replace")
    return fields


def _parse_row_description(payload: bytes) -> list[str]:
    count = struct.unpack("!h", payload[:2])[0]
    offset = 2
    names = []
    for _ in range(count):
        end = payload.index(b"\x00", offset)
        names.append(payload[offset:end].decode("utf-8", "replace"))
        offset = end + 1 + 18  # table oid, attnum, type oid, typlen, typmod, format
    return names


def _parse_data_row(payload: bytes, names: list[str]) -> dict[str, str | None]:
    count = struct.unpack("!h", payload[:2])[0]
    offset = 2
    row: dict[str, str | None] = {}
    for index in range(count):
        length = struct.unpack("!i", payload[offset : offset + 4])[0]
        offset += 4
        if length == -1:
            row[names[index] if index < len(names) else str(index)] = None
            continue
        value = payload[offset : offset + length]
        offset += length
        row[names[index] if index < len(names) else str(index)] = value.decode(
            "utf-8", "replace"
        )
    return row


class PgClient:
    """One connection, one query at a time.

    ``query`` and ``execute`` connect on first use, so a health check can build
    the client and call ``ping`` without a separate connect step.
    """

    def __init__(
        self,
        host: str = "127.0.0.1",
        port: int = 5432,
        user: str = "plat",
        database: str = "plat_main",
        timeout: float = 5.0,
    ) -> None:
        self.host = host
        self.port = int(port)
        self.user = user
        self.database = database
        self.timeout = float(timeout)
        self._sock: socket.socket | None = None

    # -- lifecycle ---------------------------------------------------------

    def connect(self) -> "PgClient":
        if self._sock is not None:
            return self
        sock = socket.create_connection((self.host, self.port), timeout=self.timeout)
        sock.settimeout(self.timeout)
        self._sock = sock
        try:
            self._startup()
        except Exception:
            self.close()
            raise
        return self

    def close(self) -> None:
        sock, self._sock = self._sock, None
        if sock is None:
            return
        try:
            sock.sendall(b"X" + struct.pack("!I", 4))
        except OSError:
            pass
        try:
            sock.close()
        except OSError:
            pass

    def __enter__(self) -> "PgClient":
        return self.connect()

    def __exit__(self, *_: object) -> None:
        self.close()

    # -- protocol ----------------------------------------------------------

    def _send(self, kind: bytes, payload: bytes) -> None:
        assert self._sock is not None
        self._sock.sendall(kind + struct.pack("!I", len(payload) + 4) + payload)

    def _read_exact(self, size: int) -> bytes:
        assert self._sock is not None
        chunks = bytearray()
        while len(chunks) < size:
            chunk = self._sock.recv(size - len(chunks))
            if not chunk:
                raise ConnectionError("postgres closed the connection")
            chunks.extend(chunk)
        return bytes(chunks)

    def _read_message(self) -> tuple[bytes, bytes]:
        header = self._read_exact(5)
        kind = header[:1]
        length = struct.unpack("!I", header[1:])[0]
        return kind, self._read_exact(length - 4)

    def _startup(self) -> None:
        params = (
            f"user\x00{self.user}\x00database\x00{self.database}\x00\x00".encode("utf-8")
        )
        body = struct.pack("!I", PROTOCOL_VERSION) + params
        assert self._sock is not None
        self._sock.sendall(struct.pack("!I", len(body) + 4) + body)
        while True:
            kind, payload = self._read_message()
            if kind == _MSG_ERROR:
                raise PgError(_parse_error(payload))
            if kind == _MSG_AUTHENTICATION:
                method = struct.unpack("!I", payload[:4])[0]
                if method != 0:
                    raise PgError(
                        {
                            "S": "FATAL",
                            "C": "28000",
                            "M": f"authentication method {method} is not supported; "
                            "configure POSTGRES_HOST_AUTH_METHOD=trust",
                        }
                    )
                continue
            if kind == _MSG_READY_FOR_QUERY:
                return
            # ParameterStatus, BackendKeyData, NoticeResponse: nothing to act on.

    def _run(self, sql: str) -> tuple[list[dict[str, str | None]], str]:
        if self._sock is None:
            self.connect()
        self._send(b"Q", sql.encode("utf-8") + b"\x00")
        names: list[str] = []
        rows: list[dict[str, str | None]] = []
        tag = ""
        while True:
            kind, payload = self._read_message()
            if kind == _MSG_ROW_DESCRIPTION:
                names = _parse_row_description(payload)
            elif kind == _MSG_DATA_ROW:
                rows.append(_parse_data_row(payload, names))
            elif kind == _MSG_COMMAND_COMPLETE:
                tag = payload.rstrip(b"\x00").decode("utf-8", "replace")
            elif kind == _MSG_EMPTY_QUERY:
                tag = "EMPTY QUERY"
            elif kind == _MSG_ERROR:
                raise PgError(_parse_error(payload))
            elif kind == _MSG_READY_FOR_QUERY:
                return rows, tag
            # ParameterStatus and NoticeResponse are legal here; ignore them.

    # -- public API --------------------------------------------------------

    def query(self, sql: str) -> list[dict[str, str | None]]:
        """Run one statement and return its rows as column-name dictionaries."""
        return self._run(sql)[0]

    def execute(self, sql: str) -> str:
        """Run one statement (or a script) and return the last command tag."""
        return self._run(sql)[1]

    def ping(self) -> bool:
        """True when the server answers a trivial query on this connection."""
        try:
            self.query("SELECT 1")
        except (PgError, OSError, ConnectionError):
            return False
        return True
