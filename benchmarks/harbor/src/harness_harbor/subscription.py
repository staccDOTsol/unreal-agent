"""Read existing Codex subscription credentials without forwarding refresh tokens."""

import json
import os
import stat
from collections.abc import Callable
from pathlib import Path


def subscription_env(getenv: Callable[[str], str | None]) -> dict[str, str]:
    token = (getenv("OPENAI_CODEX_ACCESS_TOKEN") or "").strip()
    account = (getenv("OPENAI_CODEX_ACCOUNT_ID") or "").strip()
    auth_file = (getenv("OPENAI_CODEX_AUTH_FILE") or "").strip()
    if auth_file and (token or account):
        raise ValueError("Choose a Codex auth file or inline subscription credentials")
    if not token and not account:
        codex_home = getenv("CODEX_HOME") or str(Path.home() / ".codex")
        path = (
            Path(auth_file).expanduser()
            if auth_file
            else Path(codex_home) / "auth.json"
        )
        with path.open() as source:
            info = os.fstat(source.fileno())
            if not stat.S_ISREG(info.st_mode) or info.st_mode & 0o077:
                raise ValueError("Codex auth file must be private (chmod 600)")
            try:
                auth = json.loads(source.read(1024 * 1024 + 1))
            except (ValueError, UnicodeError):
                raise ValueError("Invalid Codex auth file") from None
        if not isinstance(auth, dict) or auth.get("auth_mode") not in (None, "chatgpt"):
            raise ValueError(
                "Codex auth file must contain a ChatGPT subscription login"
            )
        tokens = auth.get("tokens") or {}
        if not isinstance(tokens, dict):
            raise ValueError("Invalid Codex subscription credentials")
        token = tokens.get("access_token")
        account = tokens.get("account_id")
    if not isinstance(token, str) or not token.strip() or token.startswith("sk-"):
        raise ValueError(
            "A ChatGPT subscription access token is required, not an API key"
        )
    if account is not None and not isinstance(account, str):
        raise ValueError("Invalid Codex account ID")
    # The runner validates expiry, account claims, and the subscription endpoint.
    # Only the access token reaches the sandbox; the login cache stays on the host.
    return {
        "OPENAI_CODEX_ACCESS_TOKEN": token.strip(),
        "OPENAI_CODEX_ACCOUNT_ID": (account or "").strip(),
    }
