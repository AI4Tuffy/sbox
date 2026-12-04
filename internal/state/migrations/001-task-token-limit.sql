UPDATE tasks SET body = json_set(CAST(body AS TEXT), '$.token_limit', ?)
WHERE json_type(CAST(body AS TEXT), '$.token_limit') IS NULL AND id <> 'master';
