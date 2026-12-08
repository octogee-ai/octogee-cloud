export class DeliveryIntentReplacedError extends Error {
    constructor(options) {
        super("Project delivery intent changed after it was opened", options);
        this.name = "DeliveryIntentReplacedError";
    }
}
