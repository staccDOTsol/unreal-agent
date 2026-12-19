from __future__ import annotations

import requests

from cairn.dispatcher.config import WorkerConfig
from cairn.dispatcher.workers.base import DriverResult, SeedSessionDriver
from cairn.dispatcher.workers.health import HealthResult


class LocalModelDriver(SeedSessionDriver):
    """Run prompts against a local Ollama model through the host CLI."""

    type_name = "local"

    def local_binary(self) -> str | None:
        return "ollama"

    def check_health(self, worker: WorkerConfig, *, timeout: float) -> HealthResult:
        base = (
            worker.env.get("LOCAL_BASE_URL")
            or worker.env.get("OLLAMA_HOST")
            or worker.env.get("OLLAMA_BASE_URL")
            or "http://127.0.0.1:11434"
        ).rstrip("/")
        if "://" not in base:
            base = "http://" + base
        if base.endswith("/v1"):
            base = base[:-3]
        try:
            response = requests.get(f"{base}/api/tags", timeout=timeout)
        except requests.RequestException as exc:
            return HealthResult(ok=False, status=None, detail=str(exc)[:200])
        ok = 200 <= response.status_code < 300
        return HealthResult(ok=ok, status=response.status_code, detail="" if ok else response.text[:200])

    def describe_health(self, worker: WorkerConfig) -> str:
        return "GET local ollama /api/tags"

    @staticmethod
    def _argv(worker: WorkerConfig, prompt: str) -> list[str]:
        model = (
            worker.env.get("LOCAL_MODEL")
            or worker.env.get("OLLAMA_MODEL")
            or "llama3.2"
        )
        return ["ollama", "run", model, prompt]

    def build_execute(self, worker: WorkerConfig, prompt: str, session: str | None) -> DriverResult:
        return DriverResult(argv=self._argv(worker, prompt), session=session)

    def build_conclude(self, worker: WorkerConfig, prompt: str, session: str) -> list[str]:
        return self._argv(worker, prompt)
