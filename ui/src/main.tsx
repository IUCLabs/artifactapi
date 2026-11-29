import { StrictMode } from 'react';
import { createRoot } from 'react-dom/client';
import { BrowserRouter } from 'react-router-dom';
import { App } from './App';
import { ApiStatusProvider } from './api/status';
import './index.css';

declare const __BASE_PATH__: string;

const basename = __BASE_PATH__.replace(/\/+$/, '') || '/';

createRoot(document.getElementById('root')!).render(
  <StrictMode>
    <BrowserRouter basename={basename}>
      <ApiStatusProvider>
        <App />
      </ApiStatusProvider>
    </BrowserRouter>
  </StrictMode>,
);
