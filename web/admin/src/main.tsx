import React from 'react';
import ReactDOM from 'react-dom/client';
import '@fontsource-variable/league-gothic';
import '@goby/shared/fonts.css';
import { App } from './App';
import './styles.css';

const rootEl = document.getElementById('root');
if (!rootEl) {
  throw new Error('Missing #root element');
}

ReactDOM.createRoot(rootEl).render(
  <React.StrictMode>
    <App />
  </React.StrictMode>,
);
