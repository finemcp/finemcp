"""A Python SDK (mcp>=2.3) Streamable HTTP server for the finemcp client interop test.

Usage: uvx --from 'mcp>=2.3,<3' python interop/py_server.py PORT
"""
import sys
from typing import Annotated

from mcp.server.mcpserver import Elicit, MCPServer, Resolve
from pydantic import BaseModel, Field

mcp = MCPServer("py-interop")


@mcp.tool()
def echo(text: str, region: Annotated[str, Field(json_schema_extra={"x-mcp-header": "Region"})] = "") -> str:
    """Echo text back with the region."""
    return f"{region}:{text}"


class Confirmation(BaseModel):
    proceed: bool


def ask_confirmation() -> Elicit[Confirmation]:
    return Elicit("Proceed?", Confirmation)


@mcp.tool()
def confirm(answer: Annotated[Confirmation, Resolve(ask_confirmation)]) -> str:
    """Needs the user's confirmation: input_required over 2026-07-28."""
    return "confirmed" if answer.proceed else "declined"


mcp.run("streamable-http", host="127.0.0.1", port=int(sys.argv[1]))
