import { getConfigVariable, debug } from "./util.js";

export default class FireflyService {
    #BASE_URL;
    #PERSONAL_TOKEN;

    constructor() {
        this.#BASE_URL = getConfigVariable("FIREFLY_URL");
        if (this.#BASE_URL.slice(-1) === "/") {
            this.#BASE_URL = this.#BASE_URL.substring(0, this.#BASE_URL.length - 1);
        }
        this.#PERSONAL_TOKEN = getConfigVariable("FIREFLY_PERSONAL_TOKEN");
        debug("FireflyService initialized with BASE_URL:", this.#BASE_URL);
    }

    async getCategories() {
        debug("FireflyService.getCategories called");
        const response = await fetch(`${this.#BASE_URL}/api/v1/categories`, {
            headers: {
                "Content-Type": "application/json",
                "Accept": "application/vnd.api+json",
                Authorization: `Bearer ${this.#PERSONAL_TOKEN}`,
                Accept: `application/json`,
                "Content-Type": "application/json",
            }
        });

        if (!response.ok) {
            const errorText = await response.text();
            debug("Error in getCategories, response not ok", response.status, errorText);
            throw new FireflyException(response.status, response, errorText);
        }

        const data = await response.json();
        debug("getCategories response data:", data);

        const categories = new Map();
        data.data.forEach(category => {
            categories.set(category.attributes.name, category.id);
        });
        debug("Parsed categories:", categories);
        return categories;
    }

    async getTransaction(transactionId) {
        const response = await fetch(`${this.#BASE_URL}/api/v1/transactions/${transactionId}`, {
            headers: {
                Authorization: `Bearer ${this.#PERSONAL_TOKEN}`,
                Accept: "application/json",
            },
        });
        if (!response.ok) {
            const errorText = await response.text();
            debug("Error in getTransaction, response not ok", response.status, errorText);
            throw new FireflyException(response.status, response, errorText);
        }
        const json = await response.json();
        return json.data.attributes.transactions; // array of splits, tags = string[]
    }
    async setCategory(transactionId, _webhookTransactions, categoryId) {
        const tag = getConfigVariable("FIREFLY_TAG", "AI categorized");
        debug("FireflyService.setCategory called for transactionId:", transactionId, "with categoryId:", categoryId);
    
        // Use live state, not the stale webhook snapshot
        const currentSplits = await this.getTransaction(transactionId);
    
        const body = {
            apply_rules: true,
            fire_webhooks: true,
            transactions: currentSplits.map(split => ({
                transaction_journal_id: split.transaction_journal_id,
                category_id: categoryId,
                tags: [...new Set([...(split.tags ?? []), tag])],
            })),
        };
    
        debug("setCategory request body:", body);
    
        const response = await fetch(`${this.#BASE_URL}/api/v1/transactions/${transactionId}`, {
            method: "PUT",
            headers: {
                Authorization: `Bearer ${this.#PERSONAL_TOKEN}`,
                Accept: "application/json",
                "Content-Type": "application/json",
            },
            body: JSON.stringify(body),
        });
    
        if (!response.ok) {
            const errorText = await response.text();
            debug("Error in setCategory, response not ok", response.status, errorText);
            throw new FireflyException(response.status, response, errorText);
        }
    
        const jsonData = await response.json();
        debug("setCategory response data:", jsonData);
        console.info("Transaction updated");
    }
}

class FireflyException extends Error {
    code;
    response;
    body;

    constructor(statusCode, response, body) {
        super(`Error while communicating with Firefly III: ${statusCode} - ${body}`);
        this.code = statusCode;
        this.response = response;
        this.body = body;
    }
}
