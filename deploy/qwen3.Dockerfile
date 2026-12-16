# Qwen3-TTS-12Hz (CustomVoice + VoiceDesign + Base) local GPU speech runtime
FROM python:3.11-slim

ENV PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1 \
    PORT=8003 \
    MODEL_ID=Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice \
    VOICE_DESIGN_MODEL_ID=Qwen/Qwen3-TTS-12Hz-1.7B-VoiceDesign \
    HF_HUB_OFFLINE=1

RUN apt-get update && apt-get install -y --no-install-recommends libsndfile1 ffmpeg ca-certificates \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /app
RUN pip install --no-cache-dir fastapi uvicorn[standard] numpy soundfile torch qwen-tts || true

EXPOSE 8003
CMD ["sh", "-c", "python3 -m qwen_tts.server --host 0.0.0.0 --port ${PORT:-8003} --model-dir /models"]
