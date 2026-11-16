import unittest
import unittest.mock
import bench

PROJECT = {"kind": "project", "project_id": "aluna"}
SOURCE = {"kind": "source", "source_id": "conv_1"}
DAY = {"kind": "day", "source_id": "conv_1", "day": "2026-11-16", "zone": "Europe/Moscow"}
UNKNOWN_DAY = dict(DAY, day="unknown")
WORKSPACE = {"kind": "workspace", "project_id": "aluna", "origin": "mac", "cwd": "/w/aluna"}


def page(items, total=None, offset=0, truncated=False):
    return {"items": items, "total": len(items) if total is None else total, "offset": offset, "limit": 30, "truncated": truncated}


def project(**kw):
    return {"ref": PROJECT, "label": "Aluna", "source_count": 3, "mixed_sources": 1, "unknown_workspace_sources": 2,
            "providers": {"claude": 2, "codex": 1}, **kw}


class FakeNodeTools(bench.Tools):
    """Node calls are canned: no process, no store."""
    def __init__(self, replies, **kw):
        super().__init__("none", "none", "owner", **kw)
        self.replies, self.requests = replies, []

    def _run(self, args, req=None, search_params=None):
        self.requests.append((args, req if search_params is None else search_params))
        r = self.replies.get(".".join(args[:2]))
        return (r, 1) if r is not None else (None, 1)


class NodeToolTests(unittest.TestCase):
    def tools(self, **replies):
        return FakeNodeTools(replies, arm="tree")

    def test_arms_and_tools(self):
        names = lambda arm: [t["name"] for t in bench.tools_for(arm)]
        self.assertEqual(names("raw"), ["search", "around", "timeline"])
        self.assertEqual(names("tree"), ["search", "around", "timeline", "list", "open"])
        for arm in ("facts", "all", "top"):
            self.assertNotIn("list", names(arm))
            self.assertNotIn("open", names(arm))
        self.assertIn("[hN узел]", bench.system_prompt("2026-11-16", "tree"))
        out, _ = FakeNodeTools({}, arm="raw").call("list", {})  # allowlist is per arm, no Minerva call
        self.assertEqual(out, "tool failed: list is not available")

    def test_list_root_renders_one_line_per_node_without_refs(self):
        unassigned = {"ref": {"kind": "unassigned"}, "label": "Без проекта", "source_count": 4, "providers": {"chatgpt": 4}}
        t = self.tools(**{"node.list": page([project(), unassigned])})
        out, _ = t.call("list", {})
        self.assertEqual(out.splitlines(), ["[h1 узел] Aluna · проект · источников 3 · claude 2, codex 1 · смешанных 1 · без workspace 2",
                                            "[h2 узел] Без проекта · без проекта · источников 4 · chatgpt 4"])
        self.assertNotIn("project_id", out)
        args, req = t.requests[0]
        self.assertEqual(args, ["node", "list"])
        self.assertEqual(req, {"space_id": "owner", "zone": "Europe/Moscow", "offset": 0, "limit": 30, "parent": {"kind": "root"}})
        self.assertEqual(t.handles.refs["h1"], PROJECT)
        self.assertEqual(t.trace[0]["status"], "ok")

    def test_list_child_with_provider_and_paging(self):
        t = self.tools(**{"node.list": page([project()]), "node.open": None})
        t.call("list", {})
        t.replies["node.list"] = page([{"ref": WORKSPACE, "label": "aluna", "source_count": 2}], total=5, offset=3, truncated=True)
        out, _ = t.call("list", {"handle": "[h1 узел]", "provider": "claude", "offset": 3, "limit": 1})
        self.assertEqual(out.splitlines(), ["[h2 узел] aluna · workspace · источников 2", "(ещё 1; offset=4)"])
        self.assertEqual(t.requests[-1][1], {"space_id": "owner", "zone": "Europe/Moscow", "offset": 3, "limit": 1,
                                             "parent": PROJECT, "provider": "claude"})

    def test_open_source_and_day_give_quote_handles(self):
        src = {"ref": SOURCE, "label": "Chat", "provider": "claude", "origin": "mac", "assignment": "alias",
               "workspace": {"cwd": "/w/aluna", "cwd_changed": True}, "mixed_sources": 1, "unknown_workspace_sources": 0,
               "record_count": 7, "source_kind": "session",
               "anchors": [{"event_id": "e1", "revision": 1}, {"event_id": "e9", "revision": 2}]}
        day = {"ref": DAY, "record_count": 3}
        unknown = {"ref": UNKNOWN_DAY, "record_count": 1}
        t = self.tools(**{"node.list": page([src]), "node.open": {"node": src, "children": page([day, unknown])}})
        t.call("list", {})
        out, _ = t.call("open", {"handle": "h1"})
        self.assertEqual(out.splitlines(), [
            "[h1 узел] Chat · session · claude, mac · назначение alias · /w/aluna · смена cwd · записей 7",
            "  [h2 цитата] первая запись", "  [h3 цитата] последняя запись", "Дочерние узлы:",
            "[h4 узел] 2026-11-16 · день · записей 3", "[h5 узел] дата неизвестна · день · записей 1"])
        self.assertEqual(t.requests[-1], (["node", "open"], {"space_id": "owner", "zone": "Europe/Moscow", "offset": 0,
                                                              "limit": 30, "node": SOURCE}))
        self.assertEqual(t.handles.refs["h2"], {"event_id": "e1", "revision": 1})
        # the anchor is a quote handle: around gets a source.around request on that event
        t.replies["source.around"] = None
        out, _ = t.call("around", {"handle": "h2"})
        self.assertEqual(out, "tool failed: around")
        self.assertEqual(t.requests[-1][0], ["source", "around"])
        self.assertEqual(t.requests[-1][1]["ref"], {"event_id": "e1", "revision": 1})
        # a day node opens too: handles are reused for the same ref
        day_open = {"node": dict(day, anchors=[{"event_id": "e1", "revision": 1}]), "children": page([])}
        t.replies["node.open"] = day_open
        out, _ = t.call("open", {"handle": "h4"})
        self.assertEqual(out.splitlines(), ["[h4 узел] 2026-11-16 · день · записей 3", "  [h2 цитата] первая запись",
                                            "(нет дочерних узлов)"])

    def test_source_node_is_within_for_search_and_timeline(self):
        src = {"ref": SOURCE, "label": "Chat", "provider": "claude", "origin": "mac"}
        t = self.tools(**{"node.list": page([src, project()])})
        t.call("list", {})
        t.replies["source.timeline"] = {"items": [], "truncated": False}
        out, _ = t.call("timeline", {"within": "h1"})
        self.assertEqual(t.requests[-1][1]["scope"], {"conversation_id": "conv_1"})
        out, _ = t.call("timeline", {"within": "h2"})  # a project node cannot scope yet
        self.assertEqual(out, "h2 is a project node: only a source node can be `within`; open it and pick a source.")
        self.assertEqual(len(t.requests), 2)
        t.runtime = object()
        t.replies["evidence.search"] = {"hits": [], "status": "no_matches"}
        t.call("search", {"query": "q", "within": "h1"})
        self.assertEqual(t.requests[-1][1]["scope"], {"conversation_id": "conv_1"})

    def test_bad_handles_are_errors_never_root(self):
        t = self.tools(**{"node.list": page([project()]), "node.open": {"node": project(), "children": page([])}})
        t.call("list", {})
        n = len(t.requests)
        for name, inp, want in [
            ("list", {"handle": "h99"}, "unknown handle h99: use a handle shown in earlier results."),
            ("list", {"handle": "nonsense"}, "unknown handle: use a handle shown in earlier results."),
            ("open", {}, "unknown handle: use a handle shown in earlier results."),
            ("open", {"handle": "h77"}, "unknown handle h77: use a handle shown in earlier results.")]:
            out, _ = t.call(name, inp)
            self.assertEqual(out, want)
        self.assertEqual(len(t.requests), n)  # no Minerva call, no silent root fallback
        self.assertEqual([r["status"] for r in t.trace[1:]], ["error"] * 4)
        # a quote handle is not a node
        t.handles.add({"ref": {"event_id": "e", "revision": 1}, "kind": "quote"})
        out, _ = t.call("open", {"handle": "h2"})
        self.assertEqual(out, "h2 is a quote, not a node: open takes a [hN узел] handle.")
        self.assertEqual(t.trace[-1]["status"], "error")
        # and a node is not around-able
        self.assertIn("h1 is a node: around needs a quote handle", t.call("around", {"handle": "h1"})[0])
        self.assertEqual(len(t.requests), n)

    def test_server_failure_and_garbage_are_errors(self):
        t = self.tools()
        t.call("list", {})  # node.list failed -> None
        self.assertEqual(t.trace[0]["status"], "error")
        t.replies["node.list"] = {"items": [{"nope": 1}], "total": 1, "offset": 0}
        self.assertEqual(t.call("list", {})[0], "unexpected tool output")
        t.replies["node.list"] = page([])
        self.assertEqual(t.call("list", {})[0], "(no results)")
        self.assertEqual(t.trace[-1]["status"], "empty")

    def test_project_map_flows_to_cli_node_calls(self):
        t = FakeNodeTools({"node.list": page([])}, arm="tree", project_map="/m/project-map.json")
        t.call("list", {})
        self.assertEqual(t.requests[0][0], ["node", "list", "--project-map", "/m/project-map.json"])
        t = FakeNodeTools({"node.list": page([])}, arm="tree")  # without a map nothing changes
        t.call("list", {})
        self.assertEqual(t.requests[0][0], ["node", "list"])

    def test_runtime_client_passes_project_map_to_serve(self):
        seen = []

        class Boom(Exception):
            pass

        def popen(args, **kw):
            seen.append(args)
            raise Boom

        with unittest.mock.patch.object(bench.subprocess, "Popen", popen):
            for pm in ("/m/p.json", None):
                with self.assertRaises(Boom):
                    bench.RuntimeClient("minerva", "/s", None, project_map=pm)
        self.assertEqual(seen[0], ["minerva", "--data", "/s", "serve", "--stdio", "--project-map", "/m/p.json"])
        self.assertEqual(seen[1], ["minerva", "--data", "/s", "serve", "--stdio"])

    def test_parser_accepts_project_map_and_tree_arm(self):
        import contextlib, io
        for argv in (["ask", "--help"], ["nuggets-run", "--help"]):
            buf = io.StringIO()
            with contextlib.redirect_stdout(buf), self.assertRaises(SystemExit):
                bench.main(argv)
            self.assertIn("--project-map", buf.getvalue())
        self.assertIn("tree", bench.ARMS)


if __name__ == "__main__":
    unittest.main()
