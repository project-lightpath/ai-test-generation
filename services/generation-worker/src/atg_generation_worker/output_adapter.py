"""Interface for profile-specific generation output policy."""

from __future__ import annotations

from typing import Any, Callable, Protocol


class OutputAdapter(Protocol):
    name: str
    instructions: str
    review_limitation: str

    def build_output_type(self, phase: str, *, config: Any, create_model: Callable, finding_id: str = "",
                          field: Callable | None = None) -> Any:
        """Build the Pydantic output model for adapter-owned phases."""

    def validate_output(self, output: dict, task: dict) -> None:
        """Validate adapter-owned Plan and Code output details."""
