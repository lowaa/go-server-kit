FROM python:3.12-slim

# Playwright's bundled node driver links libatomic, which the slim image lacks.
RUN apt-get update \
    && apt-get install -y --no-install-recommends libatomic1 \
    && rm -rf /var/lib/apt/lists/* \
    && pip install --no-cache-dir uv

WORKDIR /srv

COPY pyproject.toml uv.lock ./
RUN uv sync --frozen

COPY . .

# Playwright's API request context (used here instead of a browser page,
# since demo-api has no UI) doesn't need a browser installed.
CMD ["uv", "run", "pytest", "-v"]
