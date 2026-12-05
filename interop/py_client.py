"""Interop check: the official Python MCP SDK client against a finemcp server.

Usage: uvx --from 'mcp>=2.3' python interop/py_client.py http://127.0.0.1:PORT/
"""
import asyncio
import sys

import mcp_types as types
from mcp import Client


async def elicit(context, params):
    # The server asks with message + requestedSchema; answer like a user would.
    assert params.message == "Proceed?", params
    return types.ElicitResult(action="accept", content={"proceed": True})


async def main(url: str) -> None:
    progress = []

    async def on_progress(p, total, msg):
        progress.append((p, total))

    async with Client(url, elicitation_callback=elicit) as c:
        print("protocol:", c.protocol_version)
        assert c.protocol_version == "2026-07-28", c.protocol_version
        tools = await c.list_tools()
        names = sorted(t.name for t in tools.tools)
        assert names == ["confirm", "echo", "progress", "version"], names
        r = await c.call_tool("echo", {"text": "hi", "region": "eu-west"})
        assert not r.is_error, r
        print("echo:", r.content)
        # Non-ASCII value exercises the =?base64?...?= header encoding.
        r = await c.call_tool("echo", {"text": "hi", "region": "ünïcode"})
        assert not r.is_error, r
        r = await c.call_tool("confirm", {})
        assert not r.is_error and r.content[0].text == "confirmed", r
        print("confirm:", r.content[0].text)
        v = await c.call_tool("version", {})
        assert v.content[0].text == "2026-07-28", v.content
        r = await c.call_tool("progress", {}, progress_callback=on_progress)
        assert not r.is_error, r
        print("progress:", progress)
    print("OK")


asyncio.run(main(sys.argv[1]))
