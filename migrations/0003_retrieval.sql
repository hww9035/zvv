CREATE TABLE IF NOT EXISTS retrieval_docs (
    id TEXT PRIMARY KEY,
    source TEXT NOT NULL,
    title TEXT NOT NULL DEFAULT '',
    content TEXT NOT NULL,
    metadata JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_retrieval_docs_source ON retrieval_docs(source);

CREATE TABLE IF NOT EXISTS retrieval_chunks (
    id TEXT PRIMARY KEY,
    doc_id TEXT NOT NULL REFERENCES retrieval_docs(id) ON DELETE CASCADE,
    source TEXT NOT NULL,
    chunk_index INT NOT NULL,
    content TEXT NOT NULL,
    embedding vector(1536) NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_retrieval_chunks_doc ON retrieval_chunks(doc_id);
CREATE INDEX IF NOT EXISTS idx_retrieval_chunks_source ON retrieval_chunks(source);
CREATE INDEX IF NOT EXISTS idx_retrieval_chunks_embedding ON retrieval_chunks USING hnsw (embedding vector_cosine_ops);

CREATE TABLE IF NOT EXISTS retrieval_queries (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL DEFAULT '',
    query TEXT NOT NULL,
    source TEXT NOT NULL DEFAULT '',
    result_ids JSONB NOT NULL DEFAULT '[]'::jsonb,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS retrieval_feedback (
    id TEXT PRIMARY KEY,
    query_id TEXT NOT NULL DEFAULT '',
    doc_id TEXT NOT NULL,
    action TEXT NOT NULL,
    tenant_id TEXT NOT NULL DEFAULT '',
    session_id TEXT NOT NULL DEFAULT '',
    extra JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_retrieval_feedback_doc ON retrieval_feedback(doc_id, action);
CREATE INDEX IF NOT EXISTS idx_retrieval_feedback_tenant ON retrieval_feedback(tenant_id, action);
