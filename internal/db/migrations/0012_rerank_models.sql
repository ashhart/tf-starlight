SET LOCAL lock_timeout = '2s';

ALTER TABLE models DROP CONSTRAINT models_kind_check;
ALTER TABLE models ADD CONSTRAINT models_kind_check CHECK (kind IN ('chat', 'embedding', 'rerank'));
