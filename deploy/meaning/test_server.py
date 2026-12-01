"""Unit tests for deploy/meaning/server.py (stdlib-only, no torch required)."""

import contextlib
import importlib.util
import pathlib
import socket
import sys
import threading
import time
import types
import unittest


def _load_server():
    """Import deploy/meaning/server.py with a lightweight torch stub."""
    torch_stub = types.ModuleType("torch")

    class _FakeTensor:
        def __init__(self, rows):
            self._rows = rows

        def float(self):
            return self

        def tolist(self):
            return self._rows

    torch_stub.inference_mode = contextlib.nullcontext
    torch_stub.softmax = lambda tensor, dim=-1: tensor
    sys.modules["torch"] = torch_stub

    path = pathlib.Path(__file__).with_name("server.py")
    spec = importlib.util.spec_from_file_location("meaning_server_under_test", path)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


server = _load_server()


class FakeLogits:
    def __init__(self, rows):
        self.logits = types.SimpleNamespace(float=lambda: types.SimpleNamespace(tolist=lambda: rows))


class MeaningServerTests(unittest.TestCase):
    def setUp(self):
        self._orig_loaded = dict(server._loaded)
        self._orig_poll = server.LOCK_POLL_S
        self._orig_nli_batch = server.NLI_BATCH
        self._orig_batch = server.BATCH

    def tearDown(self):
        server._loaded.clear()
        server._loaded.update(self._orig_loaded)
        server.LOCK_POLL_S = self._orig_poll
        server.NLI_BATCH = self._orig_nli_batch
        server.BATCH = self._orig_batch

    def test_client_gone_detects_peer_close(self):
        a, b = socket.socketpair()
        try:
            self.assertFalse(server.client_gone(a))
            b.sendall(b"x")
            self.assertFalse(server.client_gone(a))
            self.assertEqual(a.recv(1), b"x")
            self.assertFalse(server.client_gone(a))
            b.close()
            self.assertTrue(server.client_gone(a))
        finally:
            a.close()
            b.close()

    def test_forward_aborts_waiting_client_on_disconnect(self):
        server.LOCK_POLL_S = 0.02
        gone = threading.Event()
        entered_body = threading.Event()
        err_box = []

        server._lock.acquire()
        try:
            def worker():
                try:
                    with server.forward(gone=gone.is_set):
                        entered_body.set()
                except Exception as exc:
                    err_box.append(exc)

            t = threading.Thread(target=worker)
            t.start()
            time.sleep(0.05)
            gone.set()
            t.join(timeout=2)
            self.assertFalse(t.is_alive(), "waiting thread did not exit after client disconnect")
        finally:
            server._lock.release()

        self.assertFalse(entered_body.is_set())
        self.assertEqual(len(err_box), 1)
        self.assertIsInstance(err_box[0], server.ClientDisconnected)

    def test_nli_sorts_by_length_and_preserves_order(self):
        server.NLI_BATCH = 2
        seen_batches = []

        def fake_tok(prems, hyps, **kwargs):
            seen_batches.append([len(p) + len(h) for p, h in zip(prems, hyps)])
            return {"pairs": list(zip(prems, hyps))}

        def fake_model(pairs):
            # Encode each item's length into its entailment score so we can verify order.
            rows = [[float(len(p)), 0.0, 0.0] for p, _ in pairs]
            return FakeLogits(rows)

        labels = {0: "entailment", 1: "neutral", 2: "contradiction"}
        server._loaded[server.DEFAULTS["nli"]] = (fake_tok, fake_model, labels)

        # Mix long and short pairs; sorting must group the two short pairs and the two long pairs.
        pairs = [
            {"premise": "x" * 100, "hypothesis": "h"},
            {"premise": "a", "hypothesis": "b"},
            {"premise": "y" * 200, "hypothesis": "h"},
            {"premise": "cc", "hypothesis": "dd"},
        ]
        res = server.nli({"pairs": pairs})
        self.assertEqual(seen_batches, [[2, 4], [101, 201]])
        got_entail = [s["entailment"] for s in res["scores"]]
        self.assertEqual(got_entail, [100.0, 1.0, 200.0, 2.0])

    def test_nli_stops_between_subbatches_when_client_disconnects(self):
        server.NLI_BATCH = 1
        calls = 0
        gone = False

        def fake_tok(prems, hyps, **kwargs):
            return {"n": len(prems)}

        def fake_model(n):
            nonlocal calls, gone
            calls += 1
            gone = True  # client times out during first sub-batch
            return FakeLogits([[0.5, 0.25, 0.25]] * n)

        labels = {0: "entailment", 1: "neutral", 2: "contradiction"}
        server._loaded[server.DEFAULTS["nli"]] = (fake_tok, fake_model, labels)

        pairs = [{"premise": "a", "hypothesis": "b"} for _ in range(4)]
        with self.assertRaises(server.ClientDisconnected):
            server.nli({"pairs": pairs}, gone=lambda: gone)
        self.assertEqual(calls, 1)

    def test_embed_stops_between_subbatches_when_client_disconnects(self):
        server.BATCH = 1
        calls = 0
        gone = False

        class FakeEmbed:
            def encode(self, batch, **kwargs):
                nonlocal calls, gone
                calls += 1
                gone = True
                return types.SimpleNamespace(tolist=lambda: [[1.0]] * len(batch))

        server._loaded[server.DEFAULTS["embed"]] = FakeEmbed()
        with self.assertRaises(server.ClientDisconnected):
            server.embed({"input": ["a", "b", "c"]}, gone=lambda: gone)
        self.assertEqual(calls, 1)


if __name__ == "__main__":
    unittest.main()
