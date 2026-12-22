-- Desde quando a equipe está com a conversa: o handoff ou a última resposta
-- humana. É daí que conta o prazo para ela voltar sozinha ao bot.
ALTER TABLE conversations ADD COLUMN human_since TEXT NOT NULL DEFAULT '';
UPDATE conversations SET human_since = updated_at WHERE state = 'human';
