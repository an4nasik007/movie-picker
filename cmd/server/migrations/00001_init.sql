-- +goose Up
CREATE TABLE users (
 id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
 email TEXT NOT NULL UNIQUE,
 password_hash TEXT NOT NULL,
 created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE TABLE watch_history (
 user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 movie_id BIGINT NOT NULL CHECK (movie_id > 0),
 created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
 PRIMARY KEY (user_id, movie_id)
);
CREATE TABLE rooms (
 id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
 host_id BIGINT NOT NULL REFERENCES users(id),
 pin CHAR(4) NOT NULL CHECK (pin ~ '^[0-9]{4}$'),
 invite_token TEXT NOT NULL UNIQUE,
 status TEXT NOT NULL DEFAULT 'lobby' CHECK (status IN ('lobby','active','finished')),
 filters JSONB NOT NULL,
 created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
 started_at TIMESTAMPTZ,
 finished_at TIMESTAMPTZ
);
CREATE UNIQUE INDEX rooms_active_pin ON rooms(pin) WHERE status = 'lobby';
CREATE TABLE room_members (
 room_id BIGINT NOT NULL REFERENCES rooms(id) ON DELETE CASCADE,
 user_id BIGINT NOT NULL REFERENCES users(id),
 joined_at TIMESTAMPTZ NOT NULL DEFAULT now(),
 PRIMARY KEY (room_id, user_id)
);
CREATE TABLE room_movies (
 room_id BIGINT NOT NULL REFERENCES rooms(id) ON DELETE CASCADE,
 movie_id BIGINT NOT NULL CHECK (movie_id > 0),
 position INT NOT NULL CHECK (position > 0),
 title TEXT NOT NULL,
 overview TEXT NOT NULL DEFAULT '',
 poster_path TEXT NOT NULL DEFAULT '',
 release_date TEXT NOT NULL DEFAULT '',
 rating NUMERIC(3,1) NOT NULL DEFAULT 0,
 PRIMARY KEY (room_id, movie_id),
 UNIQUE (room_id, position)
);
CREATE TABLE votes (
 room_id BIGINT NOT NULL,
 user_id BIGINT NOT NULL,
 movie_id BIGINT NOT NULL,
 choice TEXT NOT NULL CHECK (choice IN ('like','skip')),
 created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
 PRIMARY KEY (room_id, user_id, movie_id),
 FOREIGN KEY (room_id, user_id) REFERENCES room_members(room_id, user_id),
 FOREIGN KEY (room_id, movie_id) REFERENCES room_movies(room_id, movie_id)
);
CREATE INDEX votes_room_movie ON votes(room_id, movie_id);
CREATE TABLE matches (
 room_id BIGINT NOT NULL,
 movie_id BIGINT NOT NULL,
 created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
 PRIMARY KEY (room_id, movie_id),
 FOREIGN KEY (room_id, movie_id) REFERENCES room_movies(room_id, movie_id)
);
CREATE TABLE room_events (
 id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
 room_id BIGINT NOT NULL REFERENCES rooms(id) ON DELETE CASCADE,
 kind TEXT NOT NULL,
 payload JSONB NOT NULL,
 created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX room_events_room_id_id ON room_events(room_id, id);
CREATE TABLE pin_attempts (
 actor_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 ip TEXT NOT NULL,
 window_start TIMESTAMPTZ NOT NULL,
 failures INT NOT NULL DEFAULT 0,
 PRIMARY KEY (actor_id, ip)
);
-- +goose Down
DROP TABLE pin_attempts;
DROP TABLE room_events;
DROP TABLE matches;
DROP TABLE votes;
DROP TABLE room_movies;
DROP TABLE room_members;
DROP TABLE rooms;
DROP TABLE watch_history;
DROP TABLE users;
