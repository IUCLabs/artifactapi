import { useEffect, useRef, useState } from 'react';
import { useApiStatus } from '../api/status';
import './ApiDown.css';

const COG_PATH =
  'M43.3 6h13.4l2.2 10.6a35 35 0 0 1 8.3 3.4l9-6 9.5 9.5-6 9a35 35 0 0 1 3.4 8.3L94 43.3v13.4l-10.6 2.2a35 35 0 0 1-3.4 8.3l6 9-9.5 9.5-9-6a35 35 0 0 1-8.3 3.4L56.7 94H43.3l-2.2-10.6a35 35 0 0 1-8.3-3.4l-9 6-9.5-9.5 6-9a35 35 0 0 1-3.4-8.3L6 56.7V43.3l10.6-2.2a35 35 0 0 1 3.4-8.3l-6-9 9.5-9.5 9 6a35 35 0 0 1 8.3-3.4z';

function Cog({ className }: { className: string }) {
  return (
    <svg className={className} viewBox="0 0 100 100" aria-hidden="true">
      <path d={COG_PATH} />
      <circle cx="50" cy="50" r="14" />
    </svg>
  );
}

export function ApiDown() {
  const { nextRetryAt, retrying, retryNow } = useApiStatus();
  const [now, setNow] = useState(() => Date.now());
  const [announcement, setAnnouncement] = useState('');
  const wasRetrying = useRef(false);

  useEffect(() => {
    const id = window.setInterval(() => setNow(Date.now()), 1000);
    return () => window.clearInterval(id);
  }, []);

  useEffect(() => {
    if (retrying) setAnnouncement('Retrying…');
    else if (wasRetrying.current) setAnnouncement('Still unable to reach the API.');
    wasRetrying.current = retrying;
  }, [retrying]);

  const secs = nextRetryAt ? Math.max(0, Math.ceil((nextRetryAt - now) / 1000)) : 0;

  return (
    <div className="api-down">
      <div className="api-down-cogs">
        <Cog className="api-down-cog api-down-cog-big" />
        <Cog className="api-down-cog api-down-cog-small" />
      </div>
      <div role="alert">
        <h1 className="api-down-title">Oh no — we can't reach the API</h1>
        <p className="api-down-text">
          The ArtifactAPI service isn't responding right now. This page will reconnect on its own once it's back.
        </p>
      </div>
      <div className="api-down-actions">
        <span className="api-down-status" aria-hidden="true">
          {retrying || secs === 0 ? 'Retrying…' : `Retrying in ${secs}s`}
        </span>
        <button
          className="api-down-retry"
          onClick={() => {
            if (!retrying) retryNow();
          }}
          aria-disabled={retrying}
        >
          Retry now
        </button>
        <button className="api-down-reload" onClick={() => window.location.reload()}>
          Reload / sign in
        </button>
      </div>
      <span className="api-down-sr" role="status" aria-live="polite">
        {announcement}
      </span>
    </div>
  );
}
