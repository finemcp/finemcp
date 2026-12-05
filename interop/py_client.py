"""Interop check: the official Python MCP SDK client against a finemcp server.

Usage: uvx --from 'mcp>=2.3' python interop/py_client.py http://127.0.0.1:PORT/
"""
import asyncio
import sys

import anyio
import mcp_types as types
from mcp import Client


async def elicit(context, params):
    # The server asks with message + requestedSchema; answer like a user would.
    assert params.message == "Proceed?", params
    return types.ElicitResult(action="accept", content={"proceed": True})


async def list_roots(context):
    return types.ListRootsResult(roots=[types.Root(uri="file:///work"), types.Root(uri="file:///data")])


async def sample(context, params):
    return types.CreateMessageResult(
        role="assistant", content=types.TextContent(type="text", text="hi"), model="interop-model"
    )


async def main(url: str) -> None:
    progress = []

    async def on_progress(p, total, msg):
        progress.append((p, total))

    async with Client(url, elicitation_callback=elicit, list_roots_callback=list_roots, sampling_callback=sample) as c:
        print("protocol:", c.protocol_version)
        assert c.protocol_version == "2026-07-28", c.protocol_version
        tools = await c.list_tools()
        names = sorted(t.name for t in tools.tools)
        assert names == ["confirm", "echo", "progress", "roots", "sample", "touch", "version"], names
        r = await c.call_tool("echo", {"text": "hi", "region": "eu-west"})
        assert not r.is_error, r
        print("echo:", r.content)
        # Non-ASCII value exercises the =?base64?...?= header encoding.
        r = await c.call_tool("echo", {"text": "hi", "region": "ünïcode"})
        assert not r.is_error, r
        r = await c.call_tool("confirm", {})
        assert not r.is_error and r.content[0].text == "confirmed", r
        print("confirm:", r.content[0].text)
        r = await c.call_tool("roots", {})
        assert r.content[0].text == "file:///data,file:///work" or r.content[0].text == "file:///work,file:///data", r
        r = await c.call_tool("sample", {})
        assert r.content[0].text == "interop-model", r
        # subscriptions/listen: a tool-list change reaches the open stream.
        async with c.listen(tools_list_changed=True) as sub:
            assert sub.honored.tools_list_changed, sub.honored
            await c.call_tool("touch", {})
            with anyio.fail_after(5):
                event = await sub.__anext__()
            assert type(event).__name__ == "ToolsListChanged", event
            print("listen:", type(event).__name__)
        v = await c.call_tool("version", {})
        assert v.content[0].text == "2026-07-28", v.content
        r = await c.call_tool("progress", {}, progress_callback=on_progress)
        assert not r.is_error, r
        print("progress:", progress)
    print("OK")


asyncio.run(main(sys.argv[1]))
