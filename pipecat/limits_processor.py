"""Pipecat processors that count OpenAI and ElevenLabs usage in the gatekeeper."""
from pipecat.frames.frames import LLMContextFrame, MetricsFrame, TTSSpeakFrame
from pipecat.metrics.metrics import LLMUsageMetricsData, TTSUsageMetricsData
from pipecat.processors.frame_processor import FrameDirection, FrameProcessor

import gk


class Gate(FrameProcessor):
    """Place just before the LLM."""

    def __init__(self):
        super().__init__()
        self.pending = []  # token estimates not yet matched with real usage

    async def process_frame(self, frame, direction: FrameDirection):
        await super().process_frame(frame, direction)
        if isinstance(frame, LLMContextFrame) and direction == FrameDirection.DOWNSTREAM:
            estimate = len(str(frame.context.messages)) // 4 + 300
            r = await gk.acquire("openai", {"requests": 1, "tokens": estimate})
            if not r["allowed"]:
                await self.push_frame(TTSSpeakFrame("I'm a bit busy right now. Please ask again in a moment."))
                return
            self.pending.append(estimate)
        await self.push_frame(frame, direction)


class Meter(FrameProcessor):
    """Place just after the TTS."""

    def __init__(self, gate: Gate):
        super().__init__()
        self.gate = gate

    async def process_frame(self, frame, direction: FrameDirection):
        await super().process_frame(frame, direction)
        if isinstance(frame, MetricsFrame):
            for d in frame.data:
                if isinstance(d, LLMUsageMetricsData):
                    if self.gate.pending:
                        cost = {"tokens": d.value.total_tokens - self.gate.pending.pop(0)}
                    else:  # follow-up request after a tool call, not seen by the gate
                        cost = {"tokens": d.value.total_tokens, "requests": 1}
                    await gk.adjust("openai", cost)
                elif isinstance(d, TTSUsageMetricsData):
                    await gk.adjust("elevenlabs", {"characters": d.value})
        await self.push_frame(frame, direction)
