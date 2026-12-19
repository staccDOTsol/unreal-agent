from __future__ import annotations

from cairn.dispatcher.config import WorkerConfig
from cairn.dispatcher.workers.base import DriverResult, SeedSessionDriver
from cairn.dispatcher.workers.health import HealthResult


class GrokDriver(SeedSessionDriver):
    type_name = "grok"

    def __init__(self, local: bool = False):
        self.local = local

    def local_binary(self) -> str | None:
        return "grok"

    def check_health(self, worker: WorkerConfig, *, timeout: float) -> HealthResult:
        # Local grok uses the signed-in host CLI (~/.grok/auth.json); startup
        # binary checks handle availability in local mode.
        return HealthResult(ok=True, status=200, detail="grok host CLI")

    def describe_health(self, worker: WorkerConfig) -> str:
        return "grok local CLI session"

    def build_execute(self, worker: WorkerConfig, prompt: str, session: str | None) -> DriverResult:
        assert session is not None
        argv = [
            "grok",
            "--always-approve",
            "--no-plan",
            "--permission-mode",
            "bypassPermissions",
            "--output-format",
            "plain",
            "-s",
            session,
            "-p",
            prompt,
        ]
        model = worker.env.get("GROK_MODEL")
        if model:
            argv[1:1] = ["--model", model]
        return DriverResult(argv=argv, session=session)

    def build_conclude(self, worker: WorkerConfig, prompt: str, session: str) -> list[str]:
        argv = [
            "grok",
            "--always-approve",
            "--no-plan",
            "--permission-mode",
            "bypassPermissions",
            "--output-format",
            "plain",
            "-r",
            session,
            "-p",
            prompt,
        ]
        model = worker.env.get("GROK_MODEL")
        if model:
            argv[1:1] = ["--model", model]
        return argv
