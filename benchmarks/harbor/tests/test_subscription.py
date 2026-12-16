import asyncio
import json
import os
import unittest
from pathlib import Path
from tempfile import TemporaryDirectory
from unittest.mock import AsyncMock, patch

from harbor.models.agent.context import AgentContext
from test_install import make_agent

from harness_harbor.agent import UnrealAgent
from harness_harbor.subscription import subscription_env


class SubscriptionTests(unittest.TestCase):
    def write_auth(self, directory, **changes):
        path = directory / "auth.json"
        auth = {
            "auth_mode": "chatgpt",
            "tokens": {
                "access_token": "subscription-token",
                "account_id": "account",
                "refresh_token": "never-forward-this",
            },
        }
        auth.update(changes)
        path.write_text(json.dumps(auth))
        path.chmod(0o600)
        return path

    def test_file_uses_access_token_only_and_ignores_api_keys(self):
        with TemporaryDirectory() as temporary:
            self.write_auth(Path(temporary))
            env = {
                "CODEX_HOME": temporary,
                "OPENAI_API_KEY": "sk-do-not-use",
                "UNREAL_HARNESS_LLM_API_KEY": "sk-do-not-use-either",
            }
            self.assertEqual(
                subscription_env(env.get),
                {
                    "OPENAI_CODEX_ACCESS_TOKEN": "subscription-token",
                    "OPENAI_CODEX_ACCOUNT_ID": "account",
                },
            )

    def test_rejects_api_login_and_public_auth_file(self):
        with TemporaryDirectory() as temporary:
            path = self.write_auth(Path(temporary), auth_mode="apikey")
            env = {"OPENAI_CODEX_AUTH_FILE": str(path)}
            with self.assertRaisesRegex(ValueError, "subscription login"):
                subscription_env(env.get)
            self.write_auth(Path(temporary))
            path.chmod(0o644)
            with self.assertRaisesRegex(ValueError, "private"):
                subscription_env(env.get)

    def test_inline_credentials_and_exclusive_sources(self):
        env = {"OPENAI_CODEX_ACCESS_TOKEN": "subscription-token"}
        self.assertEqual(subscription_env(env.get)["OPENAI_CODEX_ACCOUNT_ID"], "")
        env["OPENAI_CODEX_AUTH_FILE"] = "/ignored"
        with self.assertRaisesRegex(ValueError, "Choose"):
            subscription_env(env.get)
        for token in ("", "sk-api-key"):
            with self.subTest(token=token), self.assertRaises(ValueError):
                subscription_env(
                    {
                        "OPENAI_CODEX_ACCESS_TOKEN": token,
                        "OPENAI_CODEX_ACCOUNT_ID": "account",
                    }.get
                )

    def test_run_routes_subscription_without_persisting_credentials(self):
        with TemporaryDirectory() as temporary:
            directory = Path(temporary)
            make_agent(directory)
            self.write_auth(directory)
            with patch.dict(os.environ, {"CODEX_HOME": temporary}, clear=True):
                agent = UnrealAgent(
                    bundle=temporary,
                    logs_dir=directory,
                    model_name="openai-codex/gpt-6-astra",
                    thinking_level="xhigh",
                )
                agent.exec_as_agent = AsyncMock()
                agent._upload_config_text = AsyncMock()
                asyncio.run(agent.run("Solve the task", object(), AgentContext()))
                call = agent.exec_as_agent.call_args
                self.assertEqual(
                    call.kwargs["env"]["UNREAL_HARNESS_LLM_PROVIDER"], "openai-codex"
                )
                self.assertNotIn("UNREAL_HARNESS_LLM_API_KEY", call.kwargs["env"])
                self.assertNotIn("subscription-token", call.kwargs["command"])
                request = agent._upload_config_text.call_args.kwargs["content"]
                self.assertNotIn("subscription-token", request)
                self.assertNotIn("never-forward-this", str(call))
                self.assertEqual(json.loads(request)["thinking_level"], "xhigh")


if __name__ == "__main__":
    unittest.main()
