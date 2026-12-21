import { defineService } from '@chaitin-ai/octobus-sdk';
import { handlers } from './partner-data-refresh.js';

export { handlers } from './partner-data-refresh.js';
export const service = defineService({ handlers });
