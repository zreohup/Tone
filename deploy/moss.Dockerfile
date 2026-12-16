# OpenMOSS (MOSS-VoiceGenerator + MOSS-TTS-Realtime) local GPU speech runtime
FROM python:3.11-slim

ENV PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1 \
    PORT=8004 \
    MODEL_ID=OpenMOSS/MOSS-VoiceGenerator \
    REALTIME_MODEL_ID=OpenMOSS/MOSS-TTS-Realtime \
    HF_HUB_OFFLINE=1

RUN apt-get update && apt-get install -y --no-install-recommends libsndfile1 ffmpeg ca-certificates \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /app
RUN pip install --no-cache-dir fastapi uvicorn[standard] numpy soundfile torch || true

EXPOSE 8004
CMD ["sh", "-c", "python3 -m moss_tts.server --host 0.0.0.0 --port ${PORT:-8004} --model-dir /models"]
